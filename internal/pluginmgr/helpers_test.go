package pluginmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
	"voicego/internal/testutil"
)

// testEnv is an isolated XDG/config/root fixture for pluginmgr tests.
type testEnv struct {
	t            *testing.T
	parent       string
	xdg          *testutil.XDG
	paths        configedit.Paths
	rootPath     string
	outPath      string
	alphaPath    string
	keyID        string
	priv         ed25519.PrivateKey
	pub          ed25519.PublicKey
	pubB64       string
	trustKeyPath string
	procRoot     string
	baseTime     time.Time
	ticks        atomic.Int64
}

func newTestKey(t *testing.T) (keyID string, priv ed25519.PrivateKey, pub ed25519.PublicKey, pubB64 string) {
	t.Helper()
	pub, prv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	return "test-key", prv, pub, base64.StdEncoding.EncodeToString(pub)
}

func writeTestFile(t *testing.T, p string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, data, mode); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatalf("chmod %s: %v", p, err)
	}
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	parent, err := os.MkdirTemp("", "vgp-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		_ = os.RemoveAll(parent)
		t.Fatalf("chmod temp parent: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })

	// Clear plugin-related ambient environment overrides so fixtures are
	// deterministic.
	for _, k := range []string{
		"VOICEGO_PLUGIN_INDEX", "VOICEGO_PLUGIN_TRUST_KEYS", "VOICEGO_PLUGIN_INDEX_KEY",
		"VOICEGO_CONFIG", "VOICEGO_TEST_FAILPOINT", "VOICEGO_TEST_FAILPOINT_ACTION",
		"VOICEGO_TEST_FAILPOINT_EXIT_CODE",
	} {
		t.Setenv(k, "")
	}

	xdg := testutil.NewXDGAt(t, filepath.Join(parent, "x"))
	home := filepath.Join(parent, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", home)

	paths, err := configedit.ResolvePathsFromEnv(os.Getenv)
	if err != nil {
		t.Fatalf("ResolvePathsFromEnv: %v", err)
	}
	if err := os.MkdirAll(paths.ConfigDir(), 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.MkdirAll(paths.EngineConfigDir(), 0o700); err != nil {
		t.Fatalf("mkdir engine config dir: %v", err)
	}
	rootPath := paths.RootConfig()
	outPath := filepath.Join(paths.ConfigDir(), "output-null.toml")
	alphaPath := paths.EngineConfigPath("alpha")
	sock := filepath.Join(paths.RuntimeBase, "t.sock")
	rootText := "# voicego pluginmgr test config\n" +
		"[transports.unix]\n" +
		"enabled = true\n" +
		"path = " + strconv.Quote(sock) + "\n" +
		"\n" +
		"[server]\n" +
		"log_level = \"info\"\n" +
		"\n" +
		"[defaults]\n" +
		"engine = \"alpha\"\n" +
		"output_module = \"null\"\n" +
		"\n" +
		"[[include.output]]\n" +
		"path = " + strconv.Quote(outPath) + "\n" +
		"\n" +
		"[[engines.engine]]\n" +
		"name = \"alpha\"\n" +
		"enabled = true\n" +
		"config = " + strconv.Quote(alphaPath) + "\n"
	writeTestFile(t, rootPath, []byte(rootText), 0o600)
	writeTestFile(t, outPath, []byte("# output endpoint\nname = \"null\"\nendpoint = \"null\"\n"), 0o600)
	writeTestFile(t, alphaPath, []byte("voice = \"en\"\n"), 0o600)

	keyID, priv, pub, pubB64 := newTestKey(t)
	trustPath := filepath.Join(parent, "trust-key.json")
	trustData := fmt.Sprintf("{\n  \"key_id\": %q,\n  \"public_key\": %q\n}\n", keyID, pubB64)
	writeTestFile(t, trustPath, []byte(trustData), 0o600)

	procRoot := filepath.Join(parent, "proc")
	if err := os.MkdirAll(procRoot, 0o700); err != nil {
		t.Fatalf("mkdir proc root: %v", err)
	}

	return &testEnv{
		t: t, parent: parent, xdg: xdg, paths: paths,
		rootPath: rootPath, outPath: outPath, alphaPath: alphaPath,
		keyID: keyID, priv: priv, pub: pub, pubB64: pubB64,
		trustKeyPath: trustPath, procRoot: procRoot,
		baseTime: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
	}
}

func (e *testEnv) now() time.Time {
	n := e.ticks.Add(1)
	return e.baseTime.Add(time.Duration(n) * time.Millisecond)
}

func (e *testEnv) manager(adjust ...func(*Options)) *Manager {
	e.t.Helper()
	opts := Options{
		RootPath:     e.rootPath,
		Paths:        e.paths,
		Getenv:       os.Getenv,
		Now:          e.now,
		Version:      "2.7.0",
		NoCheck:      true,
		TrustKeyPath: e.trustKeyPath,
		RuntimePath:  e.paths.RuntimeFile(),
		EUID:         1000,
		SetEUID:      true,
		ProcRoot:     e.procRoot,
		SelfPID:      4242,
		LockTimeout:  3 * time.Second,
	}
	for _, a := range adjust {
		a(&opts)
	}
	m, err := New(opts)
	if err != nil {
		e.t.Fatalf("pluginmgr.New: %v", err)
	}
	return m
}

func (e *testEnv) pluginsRoot() string { return e.paths.PluginDataDir() }
func (e *testEnv) versionDir(engine, version string) string {
	return filepath.Join(e.pluginsRoot(), engine, version)
}
func (e *testEnv) symlink(engine string) string {
	return filepath.Join(e.pluginsRoot(), "voicego-engine-"+engine)
}
func (e *testEnv) dropIn(engine string) string {
	return PluginDropInPath(e.paths, engine)
}
func (e *testEnv) ledgerPath(engine string) string {
	return filepath.Join(e.paths.LedgerDir(), engine+".json")
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func fileSHA256(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return sha256HexBytes(b)
}

type tarFixtureFile struct {
	Name string
	Data []byte
	Mode int64
}

func writeTarGzFixture(t *testing.T, outPath string, files []tarFixtureFile) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(outPath), err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		mode := f.Mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{
			Name: f.Name, Mode: mode, Size: int64(len(f.Data)),
			Typeflag: tar.TypeReg, ModTime: time.Unix(1700000000, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", f.Name, err)
		}
		if _, err := tw.Write(f.Data); err != nil {
			t.Fatalf("tar write %s: %v", f.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	writeTestFile(t, outPath, buf.Bytes(), 0o644)
}

type bundleSpec struct {
	Engine        string
	Version       string
	DisplayName   string
	Description   string
	Binary        []byte
	Template      string
	NoTemplate    bool
	License       []byte
	Extras        map[string]tarFixtureFile
	Sign          bool
	KeyID         string
	Priv          ed25519.PrivateKey
	Load          string
	MinVoicego    string
	Schema        *enginehost.PluginConfigSchema
	SchemaVersion int
	Assets        *ManifestAssets
	Voices        *ManifestVoices
	Runtime       *ManifestRuntime
	Mutate        func(*Manifest)
}

func defaultBinaryScript(engine, version string) []byte {
	return []byte("#!/bin/sh\n# voicego-engine fixture " + engine + " " + version + "\nexit 0\n")
}

func defaultVoices() *ManifestVoices {
	return &ManifestVoices{
		Mode:  "enumerated",
		Items: []ManifestVoice{{Name: "en", Language: "en"}},
	}
}

// buildBundle creates a signed or unsigned .tar.gz plugin bundle and returns
// its path and parsed manifest.
func buildBundle(t *testing.T, dir string, spec bundleSpec) (bundlePath string, m *Manifest) {
	t.Helper()
	if spec.Engine == "" {
		t.Fatal("bundleSpec.Engine is required")
	}
	if spec.Version == "" {
		t.Fatal("bundleSpec.Version is required")
	}
	if spec.DisplayName == "" {
		spec.DisplayName = "Test " + spec.Engine
	}
	if spec.Description == "" {
		spec.Description = "Fixture plugin " + spec.Engine
	}
	if spec.KeyID == "" && spec.Priv != nil {
		spec.KeyID = "test-key"
	}
	bin := spec.Binary
	if bin == nil {
		bin = defaultBinaryScript(spec.Engine, spec.Version)
	}
	license := spec.License
	if license == nil {
		license = []byte("MIT License\n\nFixture license for " + spec.Engine + ".\n")
	}
	tpl := spec.Template
	if tpl == "" && !spec.NoTemplate {
		tpl = "voice = \"en\"\n"
	}
	load := spec.Load
	if load == "" {
		load = "eager"
	}
	minVoicego := spec.MinVoicego
	if minVoicego == "" {
		minVoicego = "2.7.0"
	}

	schemaVersion := spec.SchemaVersion
	if schemaVersion == 0 {
		schemaVersion = ManifestSchemaVersionV1
	}
	if spec.Assets != nil {
		schemaVersion = ManifestSchemaVersion
	}
	manifest := &Manifest{
		SchemaVersion: schemaVersion,
		Engine:        spec.Engine,
		PluginVersion: spec.Version,
		DisplayName:   spec.DisplayName,
		Description:   spec.Description,
		Publisher:     "Test Publisher",
		Source:        &ManifestSource{URL: "https://example.test/plugins/" + spec.Engine},
		Tags:          []string{"test"},
		EngineDefaults: &ManifestEngineDefaults{
			Load: load,
		},
		Compatibility: &ManifestCompatibility{
			EngineProtocol: &EngineProtocolRange{Major: ManifestHostMajor, MinMinor: 0},
			MinVoicego:     minVoicego,
		},
		Voices:  defaultVoices(),
		Runtime: spec.Runtime,
		Files:   map[string]ManifestFile{},
	}
	if spec.Assets != nil {
		manifest.RuntimeConfig = spec.Schema
		manifest.Assets = spec.Assets
	} else {
		manifest.ConfigSchema = spec.Schema
	}
	if spec.Voices != nil {
		manifest.Voices = spec.Voices
	}

	var entries []tarFixtureFile
	addFile := func(rel string, data []byte, mode string) {
		if _, dup := manifest.Files[rel]; dup {
			t.Fatalf("duplicate bundle file %q", rel)
		}
		manifest.Files[rel] = ManifestFile{
			SHA256: sha256HexBytes(data), Size: int64(len(data)), Mode: mode,
		}
		var modeBits int64 = 0o644
		if mode == "0755" {
			modeBits = 0o755
		}
		entries = append(entries, tarFixtureFile{Name: rel, Data: data, Mode: modeBits})
	}
	binRel := EngineBinaryName(spec.Engine)
	addFile(binRel, bin, "0755")
	addFile(spec.Engine+"-LICENSE.txt", license, "0644")
	if tpl != "" {
		tplRel := spec.Engine + ".toml"
		manifest.EngineDefaults.ConfigTemplate = tplRel
		addFile(tplRel, []byte(tpl), "0644")
	}
	for rel, extra := range spec.Extras {
		data := extra.Data
		modeBits := extra.Mode
		if modeBits == 0 {
			modeBits = 0o644
		}
		var modeStr string
		switch modeBits {
		case 0o644:
			modeStr = "0644"
		case 0o755:
			modeStr = "0755"
		default:
			modeStr = fmt.Sprintf("%04o", modeBits)
		}
		manifest.Files[rel] = ManifestFile{SHA256: sha256HexBytes(data), Size: int64(len(data)), Mode: modeStr}
		entries = append(entries, tarFixtureFile{Name: rel, Data: data, Mode: modeBits})
	}
	if spec.Mutate != nil {
		spec.Mutate(manifest)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	files := make([]tarFixtureFile, 0, len(entries)+2)
	files = append(files, tarFixtureFile{Name: "plugin.json", Data: manifestBytes, Mode: 0o644})
	if spec.Sign {
		if spec.Priv == nil {
			t.Fatal("bundleSpec.Sign requires Priv")
		}
		sig := Sign(ManifestSignatureDomain, manifestBytes, spec.KeyID, spec.Priv)
		files = append(files, tarFixtureFile{Name: "plugin.json.sig", Data: sig, Mode: 0o644})
	}
	files = append(files, entries...)

	if dir == "" {
		dir = t.TempDir()
	}
	bundlePath = filepath.Join(dir, spec.Engine+"-"+spec.Version+".tar.gz")
	writeTarGzFixture(t, bundlePath, files)
	return bundlePath, manifest
}

func (e *testEnv) bundle(spec bundleSpec) (string, *Manifest) {
	e.t.Helper()
	if spec.KeyID == "" {
		spec.KeyID = e.keyID
	}
	if spec.Priv == nil {
		spec.Priv = e.priv
	}
	return buildBundle(e.t, e.parent, spec)
}

// rewriteBundleFile rebuilds a .tar.gz with one regular member's bytes
// replaced, preserving plugin.json and plugin.json.sig (so manifest signatures
// stay valid while file hashes change).
func rewriteBundleFile(t *testing.T, bundlePath, rel string, newData []byte) string {
	t.Helper()
	f, err := os.Open(bundlePath)
	if err != nil {
		t.Fatalf("open bundle: %v", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var files []tarFixtureFile
	replaced := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("tar read %s: %v", hdr.Name, err)
		}
		if hdr.Name == rel {
			data = newData
			replaced = true
		}
		files = append(files, tarFixtureFile{Name: hdr.Name, Data: data, Mode: hdr.Mode})
	}
	if !replaced {
		t.Fatalf("bundle %s has no member %q", bundlePath, rel)
	}
	out, err := os.CreateTemp(filepath.Dir(bundlePath), "tampered-*.tar.gz")
	if err != nil {
		t.Fatalf("create tampered bundle: %v", err)
	}
	outPath := out.Name()
	_ = out.Close()
	t.Cleanup(func() { _ = os.Remove(outPath) })
	writeTarGzFixture(t, outPath, files)
	return outPath
}

type catalogPluginSpec struct {
	Key          string
	DisplayName  string
	Description  string
	PublisherKey string
	SourceRepo   string
	Versions     map[string]string // version -> bundle path
	MinVoicego   string
	Voices       json.RawMessage
	ConfigSchema json.RawMessage
	Assets       []CatalogAssetDescriptor
	Mutate       func(*CatalogPlugin)
}

func buildCatalogFixture(t *testing.T, plugins ...catalogPluginSpec) *Catalog {
	t.Helper()
	cat := &Catalog{
		SchemaVersion:          CatalogSchemaVersion,
		AssetContractVersion:   CatalogAssetContractVersion,
		RequiresManifestSchema: CatalogRequiresManifest,
		GeneratedAt:            "2026-12-22T10:00:00Z",
		Plugins:                map[string]CatalogPlugin{},
	}
	for _, ps := range plugins {
		if ps.Key == "" {
			t.Fatal("catalog plugin Key is required")
		}
		cp := CatalogPlugin{
			Engine:       ps.Key,
			DisplayName:  ps.DisplayName,
			Description:  ps.Description,
			PublisherKey: ps.PublisherKey,
			SourceRepo:   ps.SourceRepo,
			Versions:     map[string]CatalogVersion{},
		}
		if cp.DisplayName == "" {
			cp.DisplayName = "Catalog " + ps.Key
		}
		if cp.Description == "" {
			cp.Description = "Catalog fixture " + ps.Key
		}
		for ver, bundlePath := range ps.Versions {
			data, err := os.ReadFile(bundlePath)
			if err != nil {
				t.Fatalf("read bundle %s: %v", bundlePath, err)
			}
			minV := ps.MinVoicego
			if minV == "" {
				minV = "2.7.0"
			}
			cv := CatalogVersion{
				PluginVersion:  ver,
				EngineProtocol: &EngineProtocolRange{Major: ManifestHostMajor, MinMinor: 0},
				MinVoicego:     minV,
				Voices:         ps.Voices,
				ConfigSchema:   ps.ConfigSchema,
				Assets: []CatalogAsset{{
					Variant: "bundled",
					OS:      runtime.GOOS,
					Arch:    runtime.GOARCH,
					URL:     "file://" + bundlePath,
					SHA256:  sha256HexBytes(data),
					Size:    int64(len(data)),
					Format:  "tar.gz",
					HostRequirements: &hostcompat.HostRequirements{
						OS: runtime.GOOS, Arch: runtime.GOARCH,
					},
				}},
			}
			cp.Versions[ver] = cv
		}
		cp.Assets = append([]CatalogAssetDescriptor(nil), ps.Assets...)
		if ps.Mutate != nil {
			ps.Mutate(&cp)
		}
		cat.Plugins[ps.Key] = cp
	}
	return cat
}

// writeCatalogFixture writes catalog JSON and, when priv != nil, a signature
// over the exact bytes, returning the index path and raw bytes.
func writeCatalogFixture(t *testing.T, dir, keyID string, priv ed25519.PrivateKey, cat *Catalog) (indexPath string, data, sig []byte) {
	t.Helper()
	data, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir catalog dir: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod catalog dir: %v", err)
	}
	indexPath = filepath.Join(dir, "plugin-index-v2.json")
	writeTestFile(t, indexPath, data, 0o644)
	if priv != nil {
		sig = Sign(IndexSignatureDomain, data, keyID, priv)
		writeTestFile(t, indexPath+".sig", sig, 0o644)
	}
	return indexPath, data, sig
}

func (e *testEnv) catalog(cat *Catalog, sign bool) (indexPath string, data, sig []byte) {
	e.t.Helper()
	dir, err := os.MkdirTemp(e.parent, "cat-")
	if err != nil {
		e.t.Fatalf("MkdirTemp catalog: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		e.t.Fatalf("chmod catalog dir: %v", err)
	}
	var priv ed25519.PrivateKey
	if sign {
		priv = e.priv
	}
	return writeCatalogFixture(e.t, dir, e.keyID, priv, cat)
}

// simpleCatalog builds a one-plugin, one-version signed-ready catalog using
// the test env's publisher key and bundle path.
func (e *testEnv) simpleCatalog(engine, version, bundlePath string) *Catalog {
	e.t.Helper()
	return buildCatalogFixture(e.t, catalogPluginSpec{
		Key:          engine,
		DisplayName:  "Test " + engine,
		PublisherKey: e.pubB64,
		SourceRepo:   "https://example.test/repo",
		Versions:     map[string]string{version: bundlePath},
	})
}

// useRemoteCatalogAssets rewrites fixture file:// asset URLs to HTTPS so a
// catalog exercises the remote catalog policy when served over HTTP(S).
func useRemoteCatalogAssets(cat *Catalog) *Catalog {
	for key, p := range cat.Plugins {
		for ver, v := range p.Versions {
			for i := range v.Assets {
				if strings.HasPrefix(strings.ToLower(v.Assets[i].URL), "file:") {
					base := filepath.Base(strings.TrimPrefix(v.Assets[i].URL, "file://"))
					v.Assets[i].URL = "https://example.test/assets/" + base
				}
			}
			p.Versions[ver] = v
		}
		cat.Plugins[key] = p
	}
	return cat
}

func testManifest(engine, version string) *Manifest {
	return &Manifest{
		SchemaVersion: ManifestSchemaVersionV1,
		Engine:        engine,
		PluginVersion: version,
		DisplayName:   "Test " + engine,
		Description:   "Fixture",
		Publisher:     "Test",
		Source:        &ManifestSource{URL: "https://example.test/plugins/" + engine},
		EngineDefaults: &ManifestEngineDefaults{
			Load:           "eager",
			ConfigTemplate: engine + ".toml",
		},
		Compatibility: &ManifestCompatibility{
			EngineProtocol: &EngineProtocolRange{Major: ManifestHostMajor, MinMinor: 0},
			MinVoicego:     "2.7.0",
		},
		Voices: defaultVoices(),
		Files: map[string]ManifestFile{
			EngineBinaryName(engine): {SHA256: sha256HexBytes([]byte("bin")), Size: 3, Mode: "0755"},
			engine + "-LICENSE.txt":  {SHA256: sha256HexBytes([]byte("lic")), Size: 3, Mode: "0644"},
			engine + ".toml":         {SHA256: sha256HexBytes([]byte("v = 1\n")), Size: 6, Mode: "0644"},
		},
	}
}

func modeOf(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("lstat %s: %v", p, err)
	}
	return fi.Mode().Perm()
}

func symlinkTarget(t *testing.T, p string) string {
	t.Helper()
	target, err := os.Readlink(p)
	if err != nil {
		t.Fatalf("readlink %s: %v", p, err)
	}
	return target
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func assertExitCode(t *testing.T, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with exit code %d, got nil", want)
	}
	if got := ExitCode(err); got != want {
		t.Fatalf("exit code = %d, want %d (err: %v)", got, want, err)
	}
}

func requireNoError(t *testing.T, err error, context string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", context, err)
	}
}
