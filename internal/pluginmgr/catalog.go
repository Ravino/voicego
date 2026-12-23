package pluginmgr

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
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
	"voicego/internal/pluginmgr/archive"
)

const (
	// CatalogTag is the fixed GitHub Releases tag hosting the static catalog.
	CatalogTag = "plugin-catalog"
	// DefaultCatalogURL is the compiled default signed catalog location; it is
	// a static Release asset URL (no GitHub API).
	DefaultCatalogURL = "https://github.com/Ravino/voicego/releases/download/" + CatalogTag + "/plugin-index.json"
	// CatalogSchemaVersion is the only catalog schema version understood.
	CatalogSchemaVersion = 1
	// MaxCatalogBytes bounds the catalog and signature downloads.
	MaxCatalogBytes         = 8 << 20
	MaxCatalogSignatureSize = 256 << 10
	// MaxIndexRedirects is the redirect budget for catalog/asset fetches.
	MaxIndexRedirects = 5
	// DefaultIndexTimeout bounds a catalog or asset fetch without ctx deadline.
	DefaultIndexTimeout = 30 * time.Second
)

// Catalog is the signed plugin-index.json schema 1.
type Catalog struct {
	SchemaVersion int                      `json:"schema_version"`
	GeneratedAt   string                   `json:"generated_at,omitempty"`
	Plugins       map[string]CatalogPlugin `json:"plugins"`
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
}

// CatalogVersion is one published version of a plugin.
type CatalogVersion struct {
	PluginVersion     string               `json:"plugin_version"`
	EngineProtocol    *EngineProtocolRange `json:"engine_protocol,omitempty"`
	MinVoicego        string               `json:"min_voicego,omitempty"`
	Voices            json.RawMessage      `json:"voices,omitempty"`
	ConfigSchema      json.RawMessage      `json:"config_schema,omitempty"`
	ModelRequirements json.RawMessage      `json:"model_requirements,omitempty"`
	Assets            []CatalogAsset       `json:"assets"`
	// ModelAssets lists optional downloadable model bundles (additive within
	// schema 1; old clients ignore the field).
	ModelAssets []CatalogModelAsset `json:"model_assets,omitempty"`
}

// CatalogAsset is one platform artifact.
type CatalogAsset struct {
	Variant string `json:"variant"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	// Optional additive fields (ignored by selection).
	Format string `json:"format,omitempty"`
}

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
	// trusted key. It gates model downloads (see ModelTrust).
	verified bool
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
func DefaultHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS13},
		ResponseHeaderTimeout: 20 * time.Second,
	}
	return &http.Client{
		Timeout:   DefaultIndexTimeout,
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

	cachePath := filepath.Join(cacheDir, "plugin-index.json")
	sigPath := cachePath + ".sig"

	if opts.Offline {
		res, err := loadCachedIndex(cachePath, sigPath, ring, opts.AllowUnsigned, src.Local)
		if err != nil {
			return nil, err
		}
		res.Warnings = append(res.Warnings, "offline mode: using cached catalog "+cachePath)
		return res, nil
	}

	data, sig, fetchErr := fetchCatalog(ctx, client, src)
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

func fetchCatalog(ctx context.Context, client *http.Client, src CatalogSource) ([]byte, []byte, error) {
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
	data, err := fetchURLBytes(ctx, client, src.URL, MaxCatalogBytes)
	if err != nil {
		return nil, nil, err
	}
	sig, err := fetchURLOptional(ctx, client, sigURL, MaxCatalogSignatureSize)
	if err != nil {
		return nil, nil, err
	}
	return data, sig, nil
}

func fetchURLBytes(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	data, found, err := fetchURLMaybe(ctx, client, rawURL, maxBytes)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("HTTP 404")
	}
	return data, nil
}

func fetchURLOptional(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	data, _, err := fetchURLMaybe(ctx, client, rawURL, maxBytes)
	return data, err
}

func fetchURLMaybe(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) ([]byte, bool, error) {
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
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

// ParseCatalog decodes and validates catalog schema 1 under the remote
// catalog policy (HTTPS or loopback HTTP assets; local file assets are
// rejected). Local indexes loaded through LoadIndex allow file:// assets.
func ParseCatalog(data []byte) (*Catalog, error) {
	return parseCatalog(data, false)
}

func parseCatalog(data []byte, allowLocalAssets bool) (*Catalog, error) {
	if len(data) == 0 {
		return nil, validationf("catalog is empty")
	}
	if len(data) > MaxCatalogBytes {
		return nil, validationf("catalog exceeds size limit")
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	var cat Catalog
	if err := dec.Decode(&cat); err != nil {
		return nil, validationf("catalog: invalid JSON: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, validationf("catalog: trailing data after JSON document")
	}
	if cat.SchemaVersion != CatalogSchemaVersion {
		return nil, validationf("catalog: unsupported schema_version %d (want %d)", cat.SchemaVersion, CatalogSchemaVersion)
	}
	if len(cat.Plugins) == 0 {
		return nil, validationf("catalog contains no plugins")
	}
	for key, p := range cat.Plugins {
		if !validEngineName(key) {
			return nil, validationf("catalog plugin key %q is not a valid engine name", key)
		}
		if p.Engine != "" && p.Engine != key {
			return nil, validationf("catalog plugin %q engine field %q does not match its key", key, p.Engine)
		}
		// publisher_key is optional: when present it must be a valid ed25519
		// public key and governs bundle verification; when absent the bundle is
		// verified under the local trust ring.
		if strings.TrimSpace(p.PublisherKey) != "" {
			if _, err := parsePublicKeyString(p.PublisherKey); err != nil {
				return nil, validationf("catalog plugin %q publisher_key: %v", key, err)
			}
		}
		if len(p.Versions) == 0 {
			return nil, validationf("catalog plugin %q has no versions", key)
		}
		for vstr, v := range p.Versions {
			if _, err := ParseSemVer(vstr); err != nil {
				return nil, validationf("catalog plugin %q version key %q: %v", key, vstr, err)
			}
			pv := strings.TrimSpace(v.PluginVersion)
			if pv == "" {
				return nil, validationf("catalog plugin %q version %q is missing plugin_version", key, vstr)
			}
			if _, err := ParseSemVer(pv); err != nil {
				return nil, validationf("catalog plugin %q version %q plugin_version %q: %v", key, vstr, pv, err)
			}
			if !SameSemVer(vstr, pv) {
				return nil, validationf("catalog plugin %q version %q plugin_version %q is not semver-equivalent", key, vstr, pv)
			}
			if v.EngineProtocol != nil && v.EngineProtocol.Major != ManifestHostMajor {
				// Incompatible entries remain in the catalog and are filtered
				// during selection; structural validity only requires sane ints.
				if v.EngineProtocol.Major < 0 {
					return nil, validationf("catalog plugin %q version %q has invalid engine_protocol.major", key, vstr)
				}
			}
			if v.MinVoicego != "" {
				if _, err := ParseSemVer(v.MinVoicego); err != nil {
					return nil, validationf("catalog plugin %q version %q min_voicego: %v", key, vstr, err)
				}
			}
			if len(v.Assets) == 0 {
				return nil, validationf("catalog plugin %q version %q has no assets", key, vstr)
			}
			seenAssets := map[string]bool{}
			for _, a := range v.Assets {
				if strings.TrimSpace(a.Variant) == "" || strings.TrimSpace(a.OS) == "" || strings.TrimSpace(a.Arch) == "" {
					return nil, validationf("catalog plugin %q version %q asset variant/os/arch are required", key, vstr)
				}
				avKey := a.Variant + "/" + a.OS + "/" + a.Arch
				if seenAssets[avKey] {
					return nil, validationf("catalog plugin %q version %q has duplicate asset %s", key, vstr, avKey)
				}
				seenAssets[avKey] = true
				if err := validateCatalogAssetURL(a.URL, allowLocalAssets); err != nil {
					return nil, validationf("catalog plugin %q version %q asset %s: %v", key, vstr, avKey, err)
				}
				rawHash, err := hex.DecodeString(a.SHA256)
				if err != nil || len(rawHash) != 32 {
					return nil, validationf("catalog plugin %q version %q asset %s has an invalid sha256", key, vstr, avKey)
				}
				if a.Size <= 0 || a.Size > archive.MaxCompressedSize {
					return nil, validationf("catalog plugin %q version %q asset %s has invalid size %d", key, vstr, avKey, a.Size)
				}
			}
			if err := validateCatalogModelAssets(key, vstr, v.ModelAssets, allowLocalAssets); err != nil {
				return nil, err
			}
		}
	}
	return &cat, nil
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

// SelectAsset chooses the best artifact for goos/goarch. An explicit variant
// overrides the default bundled > distro > native > other preference.
func SelectAsset(v *CatalogVersion, goos, goarch, variantOverride string) (*CatalogAsset, []string, error) {
	if v == nil {
		return nil, nil, runtimef("no version selected")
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
	for _, a := range v.Assets {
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
		if !strings.HasSuffix(assetURLPath(a.URL), ".tar.gz") {
			c.skipMsg = fmt.Sprintf("skipping asset %s/%s/%s (%s): unsupported archive format (only .tar.gz is supported)", a.Variant, a.OS, a.Arch, a.URL)
		}
		candidates = append(candidates, c)
	}
	if len(candidates) == 0 {
		if variantOverride != "" {
			return nil, nil, runtimef("plugin has no %s asset for %s/%s", variantOverride, goos, goarch)
		}
		return nil, nil, runtimef("plugin has no artifact for %s/%s", goos, goarch)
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
	return nil, warnings, runtimef("plugin has no supported .tar.gz artifact for %s/%s", goos, goarch)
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
