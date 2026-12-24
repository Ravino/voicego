package pluginmgr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
	"voicego/internal/testutil/failpoint"
)

// Manager implements the plugin lifecycle transactions behind
// `voicego plugin ...` (ADR-0017 report §8).
type Manager struct {
	Paths      configedit.Paths
	Root       string
	RootSource string
	Getenv     func(string) string
	Now        func() time.Time
	Version    string

	HTTPClient         *http.Client
	Offline            bool
	TrustKeyPath       string
	TrustKeys          *KeyRing
	AllowUnsigned      bool
	CatalogURL         string
	Variant            string
	NoCheck            bool
	ConformanceTimeout time.Duration
	LockTimeout        time.Duration
	// Progress, when non-nil, receives transfer progress for bundle, asset
	// and catalog downloads performed by this manager.
	Progress DownloadProgressFunc

	// Host overrides the probed host compatibility profile (tests).
	Host *hostcompat.HostProfile

	// Reload hooks.
	RuntimePath string
	EUID        int
	SetEUID     bool
	ProcRoot    string
	Signaler    ctlrt.Signaler
	SelfPID     int
	Wait        time.Duration
	NoWait      bool
}

// Options constructs a Manager. Zero fields use process environment defaults.
type Options struct {
	RootPath           string
	Paths              configedit.Paths
	Getenv             func(string) string
	Now                func() time.Time
	Version            string
	HTTPClient         *http.Client
	Offline            bool
	TrustKeyPath       string
	TrustKeys          *KeyRing
	AllowUnsigned      bool
	CatalogURL         string
	Variant            string
	NoCheck            bool
	ConformanceTimeout time.Duration
	LockTimeout        time.Duration
	Progress           DownloadProgressFunc
	Host               *hostcompat.HostProfile
	RuntimePath        string
	EUID               int
	SetEUID            bool
	ProcRoot           string
	Signaler           ctlrt.Signaler
	SelfPID            int
	Wait               time.Duration
	NoWait             bool
}

// New creates a Manager with resolved XDG paths and root config path.
func New(opts Options) (*Manager, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	paths := opts.Paths
	if paths.Home == "" && paths.ConfigHome == "" && paths.DataHome == "" && paths.StateHome == "" && paths.CacheHome == "" {
		p, err := configedit.ResolvePathsFromEnv(getenv)
		if err != nil {
			return nil, err
		}
		paths = p
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	version := opts.Version
	if version == "" {
		version = "2.7.0"
	}
	root := strings.TrimSpace(opts.RootPath)
	if root == "" {
		if v := strings.TrimSpace(getenv("VOICEGO_CONFIG")); v != "" {
			root = v
		}
	}
	source := "explicit"
	if root == "" {
		// Prefer user config, then system config.
		source = "user"
		if readableFile(paths.RootConfig()) {
			root = paths.RootConfig()
		} else if readableFile(paths.SystemRootConfig()) {
			root = paths.SystemRootConfig()
			source = "system"
		} else {
			root = paths.RootConfig()
		}
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "paths", err, "resolve root config")
	}
	lockTimeout := opts.LockTimeout
	if lockTimeout <= 0 {
		lockTimeout = 5 * time.Second
	}
	timeout := opts.ConformanceTimeout
	if timeout <= 0 {
		timeout = DefaultConformanceTimeout
	}
	euid := opts.EUID
	if !opts.SetEUID {
		euid = os.Geteuid()
	}
	rtPath := opts.RuntimePath
	if rtPath == "" {
		rtPath = paths.RuntimeFile()
	}
	return &Manager{
		Paths: paths, Root: filepath.Clean(abs), RootSource: source,
		Getenv: getenv, Now: now, Version: version,
		HTTPClient: opts.HTTPClient, Offline: opts.Offline,
		TrustKeyPath: opts.TrustKeyPath, TrustKeys: opts.TrustKeys,
		AllowUnsigned: opts.AllowUnsigned, CatalogURL: opts.CatalogURL,
		Variant: opts.Variant, NoCheck: opts.NoCheck,
		ConformanceTimeout: timeout, LockTimeout: lockTimeout,
		Progress:    opts.Progress,
		Host:        opts.Host,
		RuntimePath: rtPath, EUID: euid, SetEUID: opts.SetEUID,
		ProcRoot: opts.ProcRoot, Signaler: opts.Signaler, SelfPID: opts.SelfPID,
		Wait: opts.Wait, NoWait: opts.NoWait,
	}, nil
}

func readableFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	return err == nil && fi.Mode().IsRegular()
}

// NewService builds a configedit service for the manager root.
func (m *Manager) NewService() (*configedit.Service, error) {
	if !readableFile(m.Root) {
		return nil, usagef("root config %s does not exist or is not readable", m.Root)
	}
	svc, err := configedit.NewService(m.Root, m.Paths)
	if err != nil {
		return nil, err
	}
	svc.Now = m.Now
	svc.IDs = newDefaultResolver(m.Paths)
	return svc, nil
}

func (m *Manager) withLock(ctx context.Context, fn func(svc *configedit.Service, rec *ReconcileResult) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return wrapErr(configedit.ExitOperational, "lock", err, "context")
	}
	svc, err := m.NewService()
	if err != nil {
		return err
	}
	lock, err := configedit.AcquireLock(m.Paths.MutationLock(), m.LockTimeout)
	if err != nil {
		return err
	}
	defer lock.Release()
	rec, err := ReconcilePluginJournal(ctx, svc)
	if err != nil {
		return err
	}
	_ = m.cleanupTrash(ctx)
	return fn(svc, rec)
}

// IndexOptions returns the manager's catalog options.
func (m *Manager) IndexOptions(uploadURL string, allowUnsigned bool) IndexOptions {
	u := uploadURL
	if u == "" {
		u = m.CatalogURL
	}
	return IndexOptions{
		URL: u, TrustKeyPath: m.TrustKeyPath, TrustKeys: m.TrustKeys,
		AllowUnsigned: allowUnsigned || m.AllowUnsigned,
		Offline:       m.Offline, HTTPClient: m.HTTPClient,
		HostVersion: m.Version, Getenv: m.Getenv, Now: m.Now,
		Progress: m.Progress,
	}
}

// LoadCatalog loads and verifies the catalog.
func (m *Manager) LoadCatalog(ctx context.Context) (*IndexResult, error) {
	return LoadIndex(ctx, m.IndexOptions("", m.AllowUnsigned))
}

func (m *Manager) downloadOptions() DownloadOptions {
	return DownloadOptions{HTTPClient: m.HTTPClient, Offline: m.Offline, Getenv: m.Getenv, Progress: m.Progress}
}

func (m *Manager) localTrustRing() (*KeyRing, error) {
	return LocalTrustRing(m.TrustKeyPath, m.TrustKeys, m.Getenv)
}

func (m *Manager) pluginsRoot() string { return m.Paths.PluginDataDir() }

func symlinkPath(m *Manager, engine string) string {
	return filepath.Join(m.pluginsRoot(), EngineBinaryName(engine))
}

func versionDir(m *Manager, engine, version string) string {
	return filepath.Join(m.pluginsRoot(), engine, version)
}

func relSymlinkTarget(engine, version string) string {
	return filepath.Join(engine, version, EngineBinaryName(engine))
}

func symlinkTargetFor(engine, version string) string {
	if version == "" {
		return ""
	}
	return relSymlinkTarget(engine, version)
}

// setSymlinkAtomic atomically installs/replaces a symlink at link pointing to
// target (relative links are stored verbatim).
func setSymlinkAtomic(link, target string) error {
	dir := filepath.Dir(link)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return wrapErr(configedit.ExitOperational, "symlink", err, "create directory %s", dir)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return wrapErr(configedit.ExitOperational, "symlink", err, "chmod directory %s", dir)
	}
	if cur, err := os.Readlink(link); err == nil && cur == target {
		return nil
	}
	tmp := filepath.Join(dir, ".tmp-link-"+randomHex(8))
	if err := os.Symlink(target, tmp); err != nil {
		return wrapErr(configedit.ExitOperational, "symlink", err, "create symlink %s", link)
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return wrapErr(configedit.ExitOperational, "symlink", err, "activate symlink %s", link)
	}
	return syncDir(dir)
}

// verifyVersionDir verifies an installed version directory against its
// manifest: required files, hashes, sizes and modes, and optional expected
// manifest hash/version.
func verifyVersionDir(dir, engine, wantVersion, wantManifestSHA, hostVersion string) (*Manifest, string, map[string]string, error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", nil, conflictf("version directory %s is missing", dir)
		}
		return nil, "", nil, wrapErr(configedit.ExitOperational, "verify", err, "stat version directory %s", dir)
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return nil, "", nil, validationf("version path %s is not a regular directory", dir)
	}
	mpath := filepath.Join(dir, "plugin.json")
	mfi, err := os.Lstat(mpath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", nil, validationf("installed bundle %s is missing plugin.json", dir)
		}
		return nil, "", nil, wrapErr(configedit.ExitOperational, "verify", err, "stat %s", mpath)
	}
	if !mfi.Mode().IsRegular() || mfi.Mode().Perm() != 0o644 || mfi.Size() > 1<<20 {
		return nil, "", nil, validationf("installed manifest %s has invalid type/mode/size", mpath)
	}
	mb, err := os.ReadFile(mpath)
	if err != nil {
		return nil, "", nil, wrapErr(configedit.ExitOperational, "verify", err, "read %s", mpath)
	}
	m, err := ParseManifest(mb)
	if err != nil {
		return nil, "", nil, err
	}
	if err := ValidateManifest(m, hostVersion); err != nil {
		return nil, "", nil, err
	}
	if engine != "" && m.Engine != engine {
		return nil, "", nil, validationf("installed manifest engine %q does not match expected %q", m.Engine, engine)
	}
	if wantVersion != "" && !SameSemVer(m.PluginVersion, wantVersion) {
		return nil, "", nil, validationf("installed manifest version %q does not match expected %q", m.PluginVersion, wantVersion)
	}
	sum := sha256.Sum256(mb)
	mhash := hex.EncodeToString(sum[:])
	if wantManifestSHA != "" && !strings.EqualFold(wantManifestSHA, mhash) {
		return nil, "", nil, validationf("installed bundle %s manifest hash changed (got %s, want %s)", dir, mhash, wantManifestSHA)
	}
	files := map[string]string{archiveManifestName: "sha256:" + mhash}
	if sfi, serr := os.Lstat(filepath.Join(dir, archiveSignatureName)); serr == nil {
		if !sfi.Mode().IsRegular() || sfi.Mode().Perm() != 0o644 {
			return nil, "", nil, validationf("installed signature %s has invalid type/mode", filepath.Join(dir, archiveSignatureName))
		}
		sb, rerr := os.ReadFile(filepath.Join(dir, archiveSignatureName))
		if rerr != nil {
			return nil, "", nil, operationalf("read %s: %v", filepath.Join(dir, archiveSignatureName), rerr)
		}
		ss := sha256.Sum256(sb)
		files[archiveSignatureName] = "sha256:" + hex.EncodeToString(ss[:])
	}
	for rel, fe := range m.Files {
		p, fi2, lerr := lstatContainedRegular(dir, rel)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				return nil, "", nil, validationf("installed file %s is missing", rel)
			}
			if IsCode(lerr, configedit.ExitValidation) {
				return nil, "", nil, lerr
			}
			return nil, "", nil, operationalf("stat installed file %s: %v", rel, lerr)
		}
		if !fi2.Mode().IsRegular() || fi2.Mode()&os.ModeSymlink != 0 {
			return nil, "", nil, validationf("installed file %s is not a regular file", rel)
		}
		wantMode, _ := parseManifestMode(fe.Mode)
		if fi2.Mode().Perm() != os.FileMode(wantMode) {
			return nil, "", nil, validationf("installed file %s has mode %04o (want %04o)", rel, fi2.Mode().Perm(), wantMode)
		}
		if fi2.Size() != fe.Size {
			return nil, "", nil, validationf("installed file %s has size %d (want %d)", rel, fi2.Size(), fe.Size)
		}
		if err := VerifyBundleFileDigest(p, fe); err != nil {
			return nil, "", nil, err
		}
		files[rel] = "sha256:" + strings.ToLower(fe.SHA256)
	}
	return m, mhash, files, nil
}

const (
	archiveManifestName  = "plugin.json"
	archiveSignatureName = "plugin.json.sig"
)

func versionRecordFromBundle(vb *VerifiedBundle, asset *CatalogAsset, repo string, source LedgerSource) *VersionRecord {
	files := LedgerFileHashes(vb.Manifest)
	files[archiveManifestName] = "sha256:" + vb.ManifestSHA256
	_ = asset
	vr := &VersionRecord{
		Signed: vb.Signed, KeyID: vb.SignatureKeyID,
		Source: source, Files: files, ManifestSHA256: vb.ManifestSHA256,
	}
	if asset != nil {
		vr.Variant = asset.Variant
	}
	return vr
}

// StagedInstall carries a verified, extracted bundle awaiting activation.
type StagedInstall struct {
	Bundle   *VerifiedBundle
	Dir      string
	Version  string
	StageErr error
	Source   LedgerSource
	Asset    *CatalogAsset
}

func (m *Manager) ensurePrivate(base string, mode os.FileMode) error {
	if err := os.MkdirAll(base, mode); err != nil {
		return wrapErr(configedit.ExitOperational, "layout", err, "create directory %s", base)
	}
	if err := os.Chmod(base, mode); err != nil {
		return wrapErr(configedit.ExitOperational, "layout", err, "chmod directory %s", base)
	}
	return nil
}

func (m *Manager) ensurePluginsLayout() error {
	root := m.pluginsRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		return wrapErr(configedit.ExitOperational, "layout", err, "create plugins directory")
	}
	if err := os.Chmod(root, 0o755); err != nil {
		return wrapErr(configedit.ExitOperational, "layout", err, "chmod plugins directory")
	}
	if err := m.ensurePrivate(filepath.Join(root, ".staging"), 0o700); err != nil {
		return err
	}
	return nil
}

func stageBundle(m *Manager, vb *VerifiedBundle) (string, error) {
	if err := m.ensurePluginsLayout(); err != nil {
		return "", err
	}
	stageRoot := filepath.Join(m.pluginsRoot(), ".staging")
	dir := filepath.Join(stageRoot, vb.Manifest.Engine+"-"+randomHex(8))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", wrapErr(configedit.ExitOperational, "stage", err, "create staging directory")
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := vb.ExtractTo(dir); err != nil {
		cleanup()
		return "", err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		cleanup()
		return "", wrapErr(configedit.ExitOperational, "stage", err, "chmod staging directory")
	}
	return dir, nil
}

// Extract template bytes from a staged directory.
func readStagedTemplate(stagedDir string, vb *VerifiedBundle) ([]byte, []string, error) {
	rel := vb.TemplateRelPath()
	if rel == "" {
		return nil, nil, nil
	}
	data, err := readContainedRegular(stagedDir, rel)
	if err != nil {
		if IsCode(err, configedit.ExitValidation) {
			return nil, nil, err
		}
		return nil, nil, wrapErr(configedit.ExitOperational, "stage", err, "read config template %s", rel)
	}
	warns, verr := ValidateTemplate(vb.Manifest.Engine, vb, data)
	if verr != nil {
		return nil, warns, verr
	}
	return data, warns, nil
}

// validateEffectiveConfig validates an existing engine config file (before
// installation/update) against the manifest schema.
func validateExistingConfig(path, engine string, m *Manifest) ([]byte, []string, error) {
	if path == "" {
		return nil, nil, nil
	}
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, wrapErr(configedit.ExitOperational, "config", err, "stat engine config %s", path)
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, conflictf("engine config %s is not a regular file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, wrapErr(configedit.ExitOperational, "config", err, "read engine config %s", path)
	}
	warns, verr := ValidateConfigBytes(engine, data, m.ConfigSchemaForHost())
	if verr != nil {
		return nil, warns, verr
	}
	return data, warns, nil
}

func configPathFor(m *Manager, rootState *RootConfigState, engine string) string {
	if rootState != nil {
		if e, ok := rootState.RootEntries[engine]; ok && strings.TrimSpace(e.Config) != "" {
			return e.Config
		}
		if e, ok := rootState.Effective[engine]; ok && strings.TrimSpace(e.Config) != "" {
			return e.Config
		}
	}
	return m.Paths.EngineConfigPath(engine)
}

func confConfigData(existing, template []byte) []byte {
	if existing != nil {
		return existing
	}
	return template
}

func (m *Manager) checkConformance(ctx context.Context, binaryPath, engine string, configData []byte, skip bool) error {
	return RunConformance(ctx, binaryPath, engine, configData, m.ConformanceTimeout, skip)
}

func (m *Manager) reloadIfNeeded(ctx context.Context, noReload bool, reasons ReloadReasons) *ReloadOutcome {
	if noReload {
		return &ReloadOutcome{Skipped: true, Reason: "--no-reload: configuration changed, running daemon not notified", ExitCode: 0}
	}
	return m.AutoReload(ctx, reasons)
}

func hashBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func readFileIfExists(path string) ([]byte, bool, error) {
	if path == "" {
		return nil, false, nil
	}
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, true, conflictf("%s is not a regular file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, true, err
	}
	return data, true, nil
}

func copyLedger(l *Ledger) *Ledger {
	if l == nil {
		return nil
	}
	b, _ := json.Marshal(l)
	var out Ledger
	_ = json.Unmarshal(b, &out)
	if out.Versions == nil {
		out.Versions = map[string]*VersionRecord{}
	}
	return &out
}

func pruneVersions(m *Manager, engine string, keep ...string) []string {
	engineDir := filepath.Join(m.pluginsRoot(), engine)
	keepSet := map[string]bool{}
	for _, k := range keep {
		if k != "" {
			keepSet[k] = true
		}
	}
	var removed []string
	vers, err := os.ReadDir(engineDir)
	if err != nil {
		return nil
	}
	for _, ve := range vers {
		if !ve.IsDir() {
			continue
		}
		if !keepSet[ve.Name()] {
			p := filepath.Join(engineDir, ve.Name())
			if rerr := removeTreeSafely(p); rerr == nil {
				removed = append(removed, p)
			}
		}
	}
	sort.Strings(removed)
	return removed
}

func (m *Manager) _unused() {
	_ = runtime.GOOS
	_ = fmt.Sprintf
	_ = io.EOF
	_ = enginehost.ValidEngineName
	_ = failpoint.Hit
}
