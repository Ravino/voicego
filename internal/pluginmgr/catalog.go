package pluginmgr

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
)

const (
	// CatalogTag is the fixed GitHub Releases tag hosting the static catalog.
	CatalogTag = "plugin-catalog"
	// DefaultCatalogURL is the compiled default signed catalog location; it is
	// a static Release asset URL (no GitHub API).
	DefaultCatalogURL = "https://github.com/Ravino/voicego/releases/download/" + CatalogTag + "/plugin-index-v2.json"
	// CatalogSchemaVersion is the only catalog schema version understood.
	CatalogSchemaVersion = 2
	// MaxCatalogBytes bounds the catalog and signature downloads.
	MaxCatalogBytes         = 8 << 20
	MaxCatalogSignatureSize = 256 << 10
	// MaxIndexRedirects is the redirect budget for catalog/asset fetches.
	MaxIndexRedirects = 5
	// DefaultIndexTimeout bounds a catalog or signature fetch when the caller
	// did not set a shorter context deadline. Asset transfers use the
	// size-scaled policy in download.go instead of this fixed limit.
	DefaultIndexTimeout = 30 * time.Second
)

// IndexOptions configures catalog resolution and trust policy.
type IndexOptions struct {
	// URL overrides the catalog source (--index or VOICEGO_PLUGIN_INDEX). May
	// be an absolute local path, file:// URL, or HTTP(S) URL.
	URL string
	// TrustKeyPath is --trust-key FILE. Explicit trust keys (file, env, or
	// TrustKeys) replace embedded keys for default sources and are mandatory
	// for custom sources.
	TrustKeyPath string
	// TrustKeys is an in-memory explicit key ring (tests / library callers).
	TrustKeys     *KeyRing
	AllowUnsigned bool
	Offline       bool
	CacheDir      string
	HTTPClient    *http.Client
	HostVersion   string
	Getenv        func(string) string
	Now           func() time.Time
	// Progress, when non-nil, receives progress events while the remote
	// catalog index is fetched.
	Progress DownloadProgressFunc
}

// IndexResult is a verified catalog plus provenance and warnings.
type IndexResult struct {
	Catalog     *Catalog `json:"-"`
	Bytes       []byte
	Source      string   `json:"source"`
	FromCache   bool     `json:"from_cache"`
	Unsigned    bool     `json:"unsigned"`
	SignedKeyID string   `json:"key_id,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	// verified is set only when the catalog signature was checked against a
	// trusted key. It gates asset downloads (see AssetTrust).
	verified bool
}

// AssetTrustProof is the non-forgeable proof carried from catalog
// verification into asset download/install operations.
type AssetTrustProof struct {
	Valid         bool   `json:"valid"`
	KeyID         string `json:"key_id,omitempty"`
	CatalogSHA256 string `json:"catalog_sha256,omitempty"`
	Unsigned      bool   `json:"unsigned,omitempty"`
}

// AssetTrust returns the catalog trust proof used to gate asset downloads.
func (r *IndexResult) AssetTrust() AssetTrustProof {
	if r == nil || !r.verified || r.Unsigned || r.SignedKeyID == "" {
		unsigned := r == nil || r.Unsigned || r.SignedKeyID == ""
		id := ""
		if r != nil {
			id = r.SignedKeyID
		}
		return AssetTrustProof{Valid: false, KeyID: id, Unsigned: unsigned}
	}
	sum := sha256.Sum256(r.Bytes)
	return AssetTrustProof{Valid: true, KeyID: r.SignedKeyID, CatalogSHA256: hex.EncodeToString(sum[:])}
}

// CatalogSource is the resolved catalog location and whether it is custom.
type CatalogSource struct {
	URL    string
	Custom bool
	Local  bool
	Path   string
}

// ResolveCatalogSource applies --index / VOICEGO_PLUGIN_INDEX / default.
func ResolveCatalogSource(explicit string, getenv func(string) string) CatalogSource {
	src := strings.TrimSpace(explicit)
	custom := src != ""
	if src == "" && getenv != nil {
		src = strings.TrimSpace(getenv("VOICEGO_PLUGIN_INDEX"))
		custom = src != ""
	}
	if src == "" {
		src = DefaultCatalogURL
	}
	cs := CatalogSource{URL: src, Custom: custom}
	if strings.HasPrefix(src, "file://") {
		cs.Local = true
		if u, err := url.Parse(src); err == nil {
			cs.Path = u.Path
		}
	} else if !strings.Contains(src, "://") {
		cs.Local = true
		cs.Path = src
	}
	return cs
}

// DefaultHTTPClient returns the bounded redirect/transport client used for
// catalog and asset downloads. HTTP is permitted only for loopback hosts
// (tests and local mirrors); redirects are capped at MaxIndexRedirects and
// must stay HTTPS or loopback HTTP.
//
// The client has no overall Timeout: large asset transfers legitimately take
// longer than a fixed wall-clock limit. Connection setup, TLS handshake and
// response headers stay bounded here; catalog fetches apply DefaultIndexTimeout
// as a context deadline, and DownloadAsset applies a size-scaled total budget
// plus an idle-progress limit to the response body.
func DefaultHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS13},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= MaxIndexRedirects {
				return fmt.Errorf("too many redirects (limit %d)", MaxIndexRedirects)
			}
			// A fetch that started over HTTPS must never redirect to plain HTTP
			// (including loopback HTTP). Loopback HTTP sources (tests and local
			// mirrors) may keep redirecting within the loopback/HTTPS policy.
			if len(via) > 0 && via[0] != nil && strings.EqualFold(via[0].URL.Scheme, "https") {
				if err := validateFetchURL(req.URL.String(), false); err != nil {
					return fmt.Errorf("refusing redirect from HTTPS: %v", err)
				}
				return nil
			}
			return validateFetchURL(req.URL.String(), true)
		},
	}
}

func validateFetchURL(raw string, allowLoopbackHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %v", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Host == "" {
			return fmt.Errorf("URL %q has no host", raw)
		}
		return nil
	case "http":
		if !allowLoopbackHTTP {
			return fmt.Errorf("insecure HTTP URL %q is not allowed", raw)
		}
		host := u.Hostname()
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("insecure HTTP URL %q is only allowed for loopback test hosts", raw)
	case "file":
		return fmt.Errorf("local file URL %q is not allowed for remote fetches", raw)
	default:
		return fmt.Errorf("unsupported URL scheme %q in %q", u.Scheme, raw)
	}
}

func (o IndexOptions) cacheDir() (string, error) {
	if strings.TrimSpace(o.CacheDir) != "" {
		return o.CacheDir, nil
	}
	paths, err := configedit.ResolvePathsFromEnv(o.Getenv)
	if err != nil {
		return "", err
	}
	return paths.CatalogDir(), nil
}

func (o IndexOptions) trustRing(src CatalogSource) (*KeyRing, error) {
	explicit := NewKeyRing()
	if o.TrustKeys != nil {
		explicit.Merge(o.TrustKeys)
	}
	if strings.TrimSpace(o.TrustKeyPath) != "" {
		kr, err := LoadTrustKeyFile(o.TrustKeyPath)
		if err != nil {
			return nil, err
		}
		explicit.Merge(kr)
	}
	envKr, err := TrustKeysFromEnv(o.Getenv)
	if err != nil {
		return nil, err
	}
	explicit.Merge(envKr)
	if explicit.Len() > 0 {
		return explicit, nil
	}
	if src.Custom {
		if o.AllowUnsigned {
			return NewKeyRing(), nil
		}
		return nil, usagef("custom catalog source %s requires an explicit trust key (--trust-key FILE, VOICEGO_PLUGIN_TRUST_KEYS, or VOICEGO_PLUGIN_INDEX_KEY)", src.URL)
	}
	ring := DefaultKeyRing()
	if ring.Len() == 0 && !o.AllowUnsigned {
		return nil, usagef("no project trust key is embedded in this build for the default catalog; pass --trust-key FILE, set VOICEGO_PLUGIN_TRUST_KEYS or VOICEGO_PLUGIN_INDEX_KEY, use --allow-unsigned, or install a release build")
	}
	return ring, nil
}

// LoadIndex resolves, fetches, verifies and caches the catalog according to
// opts. Network failures fall back to a verified cache; --offline reads only
// the cache.
func LoadIndex(ctx context.Context, opts IndexOptions) (*IndexResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	src := ResolveCatalogSource(opts.URL, opts.Getenv)
	ring, err := opts.trustRing(src)
	if err != nil {
		return nil, err
	}
	cacheDir, err := opts.cacheDir()
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "catalog", err, "resolve cache directory")
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	client := opts.HTTPClient
	if client == nil {
		client = DefaultHTTPClient()
	}

	cachePath := filepath.Join(cacheDir, "plugin-index-v2.json")
	sigPath := cachePath + ".sig"

	if opts.Offline {
		res, err := loadCachedIndex(cachePath, sigPath, ring, opts.AllowUnsigned, src.Local)
		if err != nil {
			return nil, err
		}
		res.Warnings = append(res.Warnings, "offline mode: using cached catalog "+cachePath)
		return res, nil
	}

	data, sig, fetchErr := fetchCatalog(ctx, client, src, opts.Progress)
	if fetchErr != nil {
		if cached, cerr := loadCachedIndex(cachePath, sigPath, ring, opts.AllowUnsigned, src.Local); cerr == nil {
			cached.Warnings = append(cached.Warnings, fmt.Sprintf("catalog fetch failed (%v); using cached catalog", fetchErr))
			return cached, nil
		}
		return nil, wrapErr(configedit.ExitOperational, "catalog", fetchErr, "fetch catalog %s", src.URL)
	}
	cat, keyID, unsigned, warnings, verr := verifyAndParseCatalog(data, sig, ring, opts.AllowUnsigned, src.Local)
	if verr != nil {
		return nil, verr
	}
	if werr := writeIndexCache(cachePath, sigPath, data, sig); werr != nil {
		return nil, wrapErr(configedit.ExitOperational, "catalog", werr, "write catalog cache")
	}
	return &IndexResult{
		Catalog:     cat,
		Bytes:       data,
		Source:      src.URL,
		Unsigned:    unsigned,
		SignedKeyID: keyID,
		Warnings:    warnings,
		verified:    !unsigned && keyID != "",
	}, nil
}

func fetchCatalog(ctx context.Context, client *http.Client, src CatalogSource, progress DownloadProgressFunc) ([]byte, []byte, error) {
	if src.Local {
		data, err := readBoundedFile(src.Path, MaxCatalogBytes)
		if err != nil {
			return nil, nil, err
		}
		sig, err := readOptionalBoundedFile(src.Path+".sig", MaxCatalogSignatureSize)
		if err != nil {
			return nil, nil, err
		}
		return data, sig, nil
	}
	if err := validateFetchURL(src.URL, true); err != nil {
		return nil, nil, err
	}
	sigURL := src.URL + ".sig"
	if err := validateFetchURL(sigURL, true); err != nil {
		return nil, nil, err
	}
	data, err := fetchURLBytes(ctx, client, src.URL, MaxCatalogBytes, progress)
	if err != nil {
		return nil, nil, err
	}
	sig, err := fetchURLOptional(ctx, client, sigURL, MaxCatalogSignatureSize)
	if err != nil {
		return nil, nil, err
	}
	return data, sig, nil
}

func fetchURLBytes(ctx context.Context, client *http.Client, rawURL string, maxBytes int64, progress DownloadProgressFunc) ([]byte, error) {
	data, found, err := fetchURLMaybe(ctx, client, rawURL, maxBytes, progress, "")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("HTTP 404")
	}
	return data, nil
}

func fetchURLOptional(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	data, _, err := fetchURLMaybe(ctx, client, rawURL, maxBytes, nil, "")
	return data, err
}

func fetchURLMaybe(ctx context.Context, client *http.Client, rawURL string, maxBytes int64, progress DownloadProgressFunc, label string) (data []byte, found bool, err error) {
	if client == nil {
		client = DefaultHTTPClient()
	}
	// Preserve the old fixed catalog bound now that DefaultHTTPClient has no
	// overall Timeout. A caller-supplied client with its own Timeout keeps
	// governing its fetch.
	if client.Timeout == 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultIndexTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false, fmt.Errorf("invalid URL %q: %v", rawURL, err)
	}
	req.Header.Set("User-Agent", "voicego")
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, false, fmt.Errorf("HTTP %d from %s", resp.StatusCode, rawURL)
	}
	if resp.ContentLength > maxBytes {
		return nil, false, fmt.Errorf("response from %s exceeds size limit %d", rawURL, maxBytes)
	}
	body := io.Reader(resp.Body)
	var total int64
	var progressReader *downloadProgressReader
	if progress != nil {
		label = downloadLabelFromURL(rawURL, label)
		if label == "download" {
			label = "catalog index"
		}
		if resp.ContentLength > 0 && resp.ContentLength <= maxBytes {
			total = resp.ContentLength
		}
		progressReader = &downloadProgressReader{r: resp.Body, fn: progress, label: label, total: total}
		body = progressReader
		progress(DownloadProgress{Label: label, Phase: DownloadPhaseStart, Total: total})
		defer func() {
			phase := DownloadPhaseComplete
			if err != nil {
				phase = DownloadPhaseFailed
			}
			progress(DownloadProgress{Label: label, Phase: phase, Bytes: progressReader.bytes, Total: total})
		}()
	}
	data, err = io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxBytes {
		return nil, false, fmt.Errorf("response from %s exceeds size limit %d", rawURL, maxBytes)
	}
	return data, true, nil
}

func readBoundedFile(p string, maxBytes int64) ([]byte, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds size limit %d", p, maxBytes)
	}
	return os.ReadFile(p)
}

func readOptionalBoundedFile(p string, maxBytes int64) ([]byte, error) {
	fi, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("%s exceeds size limit %d", p, maxBytes)
	}
	return os.ReadFile(p)
}

func loadCachedIndex(cachePath, sigPath string, ring *KeyRing, allowUnsigned, allowLocalAssets bool) (*IndexResult, error) {
	data, err := readBoundedFile(cachePath, MaxCatalogBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, operationalf("no cached catalog at %s", cachePath)
		}
		return nil, wrapErr(configedit.ExitOperational, "catalog", err, "read cached catalog")
	}
	sig, err := readOptionalBoundedFile(sigPath, MaxCatalogSignatureSize)
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "catalog", err, "read cached catalog signature")
	}
	cat, keyID, unsigned, warnings, verr := verifyAndParseCatalog(data, sig, ring, allowUnsigned, allowLocalAssets)
	if verr != nil {
		return nil, verr
	}
	return &IndexResult{
		Catalog:     cat,
		Bytes:       data,
		Source:      cachePath,
		FromCache:   true,
		Unsigned:    unsigned,
		SignedKeyID: keyID,
		Warnings:    warnings,
		verified:    !unsigned && keyID != "",
	}, nil
}

func verifyAndParseCatalog(data, sig []byte, ring *KeyRing, allowUnsigned, allowLocalAssets bool) (*Catalog, string, bool, []string, error) {
	var warnings []string
	keyID := ""
	unsigned := false
	switch {
	case len(sig) == 0:
		if !allowUnsigned {
			return nil, "", false, nil, validationf("catalog is unsigned; pass --allow-unsigned to accept an unsigned catalog")
		}
		unsigned = true
		warnings = append(warnings, "catalog is unsigned (--allow-unsigned)")
	case ring == nil || ring.Len() == 0:
		return nil, "", false, nil, validationf("catalog signature present but no trusted key is configured to verify it")
	default:
		id, err := ring.Verify(IndexSignatureDomain, data, sig)
		if err != nil {
			return nil, "", false, nil, validationf("catalog signature verification failed: %v", err)
		}
		keyID = id
	}
	cat, err := parseCatalog(data, allowLocalAssets)
	if err != nil {
		return nil, "", false, nil, err
	}
	return cat, keyID, unsigned, warnings, nil
}

func writeIndexCache(cachePath, sigPath string, data, sig []byte) error {
	dir := filepath.Dir(cachePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	if err := atomicWriteFile(cachePath, data, 0o600); err != nil {
		return err
	}
	if len(sig) > 0 {
		if err := atomicWriteFile(sigPath, sig, 0o600); err != nil {
			return err
		}
	} else if err := os.Remove(sigPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// atomicWriteFile writes data via a same-directory temp file, fsync, rename and
// directory fsync.
func atomicWriteFile(dest string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(dest)
	f, err := os.CreateTemp(dir, ".voicego-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if err := f.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// ParseCatalog decodes and validates catalog schema 2 under the remote
// catalog policy (HTTPS or loopback HTTP assets; local file assets are
// rejected). Local indexes loaded through LoadIndex allow file:// assets.
func ParseCatalog(data []byte) (*Catalog, error) {
	return parseCatalog(data, false)
}

func parseCatalog(data []byte, allowLocalAssets bool) (*Catalog, error) {
	return parseCatalogV2(data, allowLocalAssets)
}

// LookupPlugin resolves a catalog plugin by engine key or display name
// (case-insensitive).
func (c *Catalog) LookupPlugin(idOrName string) (string, *CatalogPlugin, bool) {
	if c == nil {
		return "", nil, false
	}
	q := strings.TrimSpace(idOrName)
	if q == "" {
		return "", nil, false
	}
	if p, ok := c.Plugins[q]; ok {
		cp := p
		return q, &cp, true
	}
	lq := strings.ToLower(q)
	keys := make([]string, 0, len(c.Plugins))
	for k := range c.Plugins {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		p := c.Plugins[k]
		if strings.ToLower(k) == lq || strings.ToLower(p.DisplayName) == lq {
			cp := p
			return k, &cp, true
		}
	}
	return "", nil, false
}

// VersionCompatible reports whether a catalog version is compatible with this
// voicego build.
func VersionCompatible(v *CatalogVersion, hostVersion string) bool {
	if v == nil {
		return false
	}
	if v.EngineProtocol != nil {
		if v.EngineProtocol.Major != ManifestHostMajor || v.EngineProtocol.MinMinor > ManifestHostMinor {
			return false
		}
	}
	if v.MinVoicego != "" {
		host, err := ParseSemVer(hostVersion)
		if err != nil {
			host, _ = ParseSemVer("2.7.0")
		}
		need, err := ParseSemVer(v.MinVoicego)
		if err != nil {
			return false
		}
		if CompareSemVer(host, need) < 0 {
			return false
		}
	}
	return true
}

// CompatibleVersions returns version keys sorted newest first that are
// compatible with hostVersion.
func (p *CatalogPlugin) CompatibleVersions(hostVersion string) []string {
	var out []string
	for vstr := range p.Versions {
		v := p.Versions[vstr]
		if VersionCompatible(&v, hostVersion) {
			out = append(out, vstr)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := ParseSemVer(out[i])
		b, _ := ParseSemVer(out[j])
		return CompareSemVer(a, b) > 0
	})
	return out
}

// SelectVersion picks the requested version or the newest compatible one.
func (p *CatalogPlugin) SelectVersion(pluginKey, requested, hostVersion string) (*CatalogVersion, error) {
	if requested != "" {
		v, ok := p.Versions[requested]
		if !ok {
			return nil, validationf("plugin %s has no version %s", pluginKey, requested)
		}
		if !VersionCompatible(&v, hostVersion) {
			return nil, validationf("plugin %s version %s is not compatible with this voicego build", pluginKey, requested)
		}
		cp := v
		return &cp, nil
	}
	versions := p.CompatibleVersions(hostVersion)
	if len(versions) == 0 {
		return nil, validationf("plugin %s has no version compatible with this voicego build", pluginKey)
	}
	v := p.Versions[versions[0]]
	return &v, nil
}

// selectCatalogVersion resolves the canonical catalog version key together
// with its value for an install/update request.
func selectCatalogVersion(p *CatalogPlugin, pluginKey, requested, hostVersion string) (string, *CatalogVersion, error) {
	cv, err := p.SelectVersion(pluginKey, requested, hostVersion)
	if err != nil {
		return "", nil, err
	}
	target := requested
	if target == "" {
		vers := p.CompatibleVersions(hostVersion)
		if len(vers) == 0 {
			return "", nil, validationf("plugin %s has no version compatible with this voicego build", pluginKey)
		}
		target = vers[0]
		cp := p.Versions[target]
		cv = &cp
	}
	return target, cv, nil
}

// SelectAsset chooses the best artifact for goos/goarch on the probed host.
// It is a compatibility wrapper around SelectAssetForHost; production callers
// with an explicit manager host profile should use SelectAssetForHost.
func SelectAsset(v *CatalogVersion, goos, goarch, variantOverride string) (*CatalogAsset, []string, error) {
	host := hostcompat.HostProfile{OS: goos, Arch: goarch}
	if p, err := hostcompat.Probe(); err == nil && p != nil {
		host = *p
		if goos != "" {
			host.OS = goos
		}
		if goarch != "" {
			host.Arch = goarch
		}
	}
	asset, _, warns, err := SelectAssetForHost(v, host, variantOverride)
	if err != nil {
		var se *hostcompat.SelectionError
		if errors.As(err, &se) {
			return nil, warns, wrapErr(configedit.ExitValidation, "asset", se, "select asset for %s", se.AssetID)
		}
		return nil, warns, err
	}
	return asset, warns, nil
}

// versionAssetsForHost filters version bundle assets by the optional variant
// override and orders them identically to SelectAssetForHost candidate order:
// bundled=0, distro=1, native=2, other=3, then variant/OS/arch/URL. Views use
// the same ordering to map rejection Order values back to real asset metadata.
func versionAssetsForHost(v *CatalogVersion, variantOverride string) []CatalogAsset {
	if v == nil {
		return nil
	}
	out := make([]CatalogAsset, 0, len(v.Assets))
	for _, a := range v.Assets {
		if variantOverride != "" && a.Variant != variantOverride {
			continue
		}
		out = append(out, a)
	}
	prioOf := func(variant string) int {
		switch variant {
		case "bundled":
			return 0
		case "distro":
			return 1
		case "native":
			return 2
		default:
			return 3
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if pa, pb := prioOf(a.Variant), prioOf(b.Variant); pa != pb {
			return pa < pb
		}
		if a.Variant != b.Variant {
			return a.Variant < b.Variant
		}
		if a.OS != b.OS {
			return a.OS < b.OS
		}
		if a.Arch != b.Arch {
			return a.Arch < b.Arch
		}
		return a.URL < b.URL
	})
	return out
}

// SelectAssetForHost chooses the oldest compatible version bundle artifact for
// host. OS/arch filtering happens first (asset platform plus requirements), then
// hostcompat.SelectArtifact selects by lowest libc/kernel/glibcxx requirement
// with deterministic bundled=0, distro=1, native=2 variant priority and
// variant/URL tie-break. Assets without host_requirements are rejected fail
// closed. The returned Selection records every rejected variant with its unmet
// constraints; when nothing is compatible a typed *hostcompat.SelectionError is
// returned before any download.
func SelectAssetForHost(v *CatalogVersion, host hostcompat.HostProfile, variantOverride string) (*CatalogAsset, *hostcompat.Selection, []string, error) {
	if v == nil {
		return nil, nil, nil, runtimef("no version selected")
	}
	if host.OS == "" {
		host.OS = runtime.GOOS
	}
	if host.Arch == "" {
		host.Arch = runtime.GOARCH
	}
	assetID := "plugin"
	if strings.TrimSpace(v.PluginVersion) != "" {
		assetID = "plugin@" + v.PluginVersion
	}
	type ranked struct {
		asset CatalogAsset
		order int
	}
	orderedAssets := versionAssetsForHost(v, variantOverride)
	if len(orderedAssets) == 0 {
		if variantOverride != "" {
			return nil, nil, nil, runtimef("plugin has no %s asset for %s/%s", variantOverride, host.OS, host.Arch)
		}
		return nil, nil, nil, runtimef("plugin has no artifact for %s/%s", host.OS, host.Arch)
	}
	matched := make([]ranked, len(orderedAssets))
	for i, a := range orderedAssets {
		matched[i] = ranked{asset: a}
	}
	var warnings []string
	var custom []hostcompat.Rejection
	candidates := make([]hostcompat.ArtifactCandidate, 0, len(matched))
	byOrder := map[int]*CatalogAsset{}
	unsupportedOnly := true
	for i := range matched {
		a := matched[i].asset
		order := i + 1
		matched[i].order = order
		addReject := func(unmet ...string) {
			custom = append(custom, hostcompat.Rejection{Variant: a.Variant, Order: order, Unmet: unmet})
		}
		if !strings.HasSuffix(assetURLPath(a.URL), ".tar.gz") {
			unsupportedOnly = unsupportedOnly && true
			warnings = append(warnings, fmt.Sprintf("skipping asset %s/%s/%s (%s): unsupported archive format (only .tar.gz is supported)", a.Variant, a.OS, a.Arch, a.URL))
			addReject("unsupported archive format (only .tar.gz is supported)")
			continue
		}
		unsupportedOnly = false
		if a.OS != host.OS || a.Arch != host.Arch {
			var unmet []string
			if a.OS != host.OS {
				unmet = append(unmet, fmt.Sprintf("os: requires %s, host is %s", a.OS, describeHostValue(host.OS)))
			}
			if a.Arch != host.Arch {
				unmet = append(unmet, fmt.Sprintf("arch: requires %s, host is %s", a.Arch, describeHostValue(host.Arch)))
			}
			addReject(unmet...)
			continue
		}
		if a.HostRequirements == nil {
			addReject("host_requirements is missing")
			continue
		}
		req := *a.HostRequirements
		if err := hostcompat.ValidateHostRequirements(req); err != nil {
			addReject("invalid host_requirements: " + err.Error())
			continue
		}
		if req.OS == "any" || req.Arch == "any" || req.OS != a.OS || req.Arch != a.Arch {
			addReject(fmt.Sprintf("host_requirements os/arch %s/%s does not match asset %s/%s", req.OS, req.Arch, a.OS, a.Arch))
			continue
		}
		c := hostcompat.ArtifactCandidate{Variant: a.Variant, HostRequirements: req, Order: order}
		candidates = append(candidates, c)
		ac := a
		byOrder[order] = &ac
	}
	sortRejections := func(rs []hostcompat.Rejection) {
		sort.SliceStable(rs, func(i, j int) bool {
			if rs[i].Selected != rs[j].Selected {
				return rs[i].Selected
			}
			if rs[i].Order != rs[j].Order {
				return rs[i].Order < rs[j].Order
			}
			return rs[i].Variant < rs[j].Variant
		})
	}
	if len(candidates) == 0 {
		sortRejections(custom)
		if unsupportedOnly && len(custom) > 0 && len(warnings) > 0 {
			return nil, nil, warnings, runtimef("plugin has no supported .tar.gz artifact for %s/%s", host.OS, host.Arch)
		}
		sel := &hostcompat.Selection{Host: host, Rejected: custom}
		return nil, sel, warnings, &hostcompat.SelectionError{AssetID: assetID, Host: host, Rejected: custom}
	}
	sel, err := hostcompat.SelectArtifact(assetID, host, candidates)
	if err != nil {
		if sel != nil {
			sel.Host = host
			sel.Rejected = append(sel.Rejected, custom...)
			sortRejections(sel.Rejected)
		}
		var se *hostcompat.SelectionError
		if errors.As(err, &se) {
			if sel != nil {
				se.Rejected = append([]hostcompat.Rejection(nil), sel.Rejected...)
			}
			return nil, sel, warnings, se
		}
		return nil, sel, warnings, err
	}
	if sel == nil || sel.Chosen == nil {
		return nil, sel, warnings, runtimef("plugin has no compatible artifact for %s/%s", host.OS, host.Arch)
	}
	chosen := byOrder[sel.Chosen.Order]
	if chosen == nil {
		return nil, sel, warnings, runtimef("plugin artifact selection returned unknown order %d", sel.Chosen.Order)
	}
	sel.Rejected = append(sel.Rejected, custom...)
	sortRejections(sel.Rejected)
	cp := *chosen
	return &cp, sel, warnings, nil
}

// verifyStagedVersionAsset re-checks the selected bundle asset after download
// or staging, before activation. The staged archive must still satisfy the
// selected host requirements and match the catalog sha256 and size.
func verifyStagedVersionAsset(host hostcompat.HostProfile, asset *CatalogAsset, path string) error {
	if asset == nil {
		return validationf("selected version asset is missing")
	}
	if asset.HostRequirements == nil {
		return validationf("selected version asset %s/%s is missing host_requirements", asset.Variant, asset.URL)
	}
	if err := hostcompat.ValidateHostRequirements(*asset.HostRequirements); err != nil {
		return wrapErr(configedit.ExitValidation, "asset", err, "validate host_requirements for %s", asset.Variant)
	}
	if unmet := hostcompat.UnmetConstraints(host, *asset.HostRequirements); len(unmet) > 0 {
		se := &hostcompat.SelectionError{
			AssetID: asset.Variant,
			Host:    host,
			Rejected: []hostcompat.Rejection{{
				Variant: asset.Variant, Order: 1, Unmet: unmet,
			}},
		}
		return wrapErr(configedit.ExitValidation, "asset", se, "re-check host compatibility for %s", asset.Variant)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "install", err, "stat staged asset %s", path)
	}
	if !fi.Mode().IsRegular() {
		return validationf("staged asset %s is not a regular file", path)
	}
	if asset.Size > 0 && fi.Size() != asset.Size {
		return validationf("staged asset %s size %d does not match catalog size %d", asset.Variant, fi.Size(), asset.Size)
	}
	sum, exists, err := fileSHA256Hex(path)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "install", err, "hash staged asset %s", path)
	}
	if !exists || !strings.EqualFold(sum, asset.SHA256) {
		return validationf("staged asset %s sha256 %s does not match catalog sha256 %s", asset.Variant, sum, asset.SHA256)
	}
	return nil
}

func describeHostValue(v string) string {
	if v == "" {
		return "unknown"
	}
	return v
}

func assetURLPath(raw string) string {
	if strings.HasPrefix(raw, "file://") {
		if u, err := url.Parse(raw); err == nil {
			return u.Path
		}
	}
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" {
		return u.Path
	}
	return raw
}

// Search returns catalog plugin keys matching query in key, display name,
// description, tags or engine (case-insensitive substring). An empty query
// matches all plugins. Results are sorted by key.
func (c *Catalog) Search(query string) []string {
	if c == nil {
		return nil
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var out []string
	for key, p := range c.Plugins {
		if q == "" {
			out = append(out, key)
			continue
		}
		hay := []string{key, p.Engine, p.DisplayName, p.Description, strings.Join(p.Tags, " ")}
		for _, h := range hay {
			if strings.Contains(strings.ToLower(h), q) {
				out = append(out, key)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// validateLocalFileURL validates an absolute file:// URL without host, query
// or fragment. Local file assets are accepted only for explicitly local
// catalog indexes.
func validateLocalFileURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid file URL %q: %v", raw, err)
	}
	if !strings.EqualFold(u.Scheme, "file") || u.Host != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("file URL %q must be file:///absolute/path without host, query or fragment", raw)
	}
	if u.Path == "" || !strings.HasPrefix(u.Path, "/") || strings.ContainsRune(u.Path, 0) {
		return fmt.Errorf("file URL %q must name an absolute path", raw)
	}
	return nil
}

func validateCatalogAssetURL(raw string, allowLocal bool) error {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(trimmed), "file:") {
		if !allowLocal {
			return fmt.Errorf("local file URL %q is only allowed in a local catalog index", raw)
		}
		return validateLocalFileURL(raw)
	}
	return validateFetchURL(trimmed, true)
}

// CatalogAssetURL maps a local path asset URL to a filesystem path when
// applicable.
func CatalogAssetURL(a CatalogAsset) (localPath string, isLocal bool, err error) {
	raw := a.URL
	if strings.HasPrefix(strings.ToLower(raw), "file:") {
		if perr := validateLocalFileURL(raw); perr != nil {
			return "", false, perr
		}
		u, perr := url.Parse(raw)
		if perr != nil {
			return "", false, perr
		}
		return u.Path, true, nil
	}
	if !strings.Contains(raw, "://") {
		return raw, true, nil
	}
	if err := validateFetchURL(raw, true); err != nil {
		return "", false, err
	}
	return "", false, nil
}

// ValidateAssetURL verifies URL safety for an individual asset fetch.
func ValidateAssetURL(raw string) error {
	// path.Clean is referenced to keep URL path joining behaviour explicit.
	_ = path.Clean
	return validateFetchURL(raw, true)
}
