package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"voicego/internal/configedit"
	"voicego/internal/ctl"
	"voicego/internal/ctlrt"
	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
	"voicego/internal/pluginmgr"
	vgruntime "voicego/internal/runtime"
	"voicego/internal/testutil"
)

// pluginTestEnv is an isolated XDG/config/proc fixture for CLI tests.
type pluginTestEnv struct {
	t            *testing.T
	parent       string
	xdg          *testutil.XDG
	paths        configedit.Paths
	rootPath     string
	alphaPath    string
	trustKeyPath string
	procRoot     string
	keyID        string
	priv         ed25519.PrivateKey
	pub          ed25519.PublicKey
	pubB64       string
	baseTime     time.Time
	ticks        atomic.Int64
}

func newPluginTestEnv(t *testing.T) *pluginTestEnv {
	t.Helper()
	parent, err := os.MkdirTemp("", "vgc-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		_ = os.RemoveAll(parent)
		t.Fatalf("chmod temp parent: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })

	for _, k := range []string{
		"VOICEGO_PLUGIN_INDEX", "VOICEGO_PLUGIN_TRUST_KEYS", "VOICEGO_PLUGIN_INDEX_KEY",
		"VOICEGO_CONFIG", "VOICEGO_TEST_FAILPOINT", "VOICEGO_TEST_FAILPOINT_ACTION",
		"VOICEGO_TEST_FAILPOINT_EXIT_CODE", "NO_COLOR",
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
	writeTestFixture(t, paths.ConfigDir(), nil, 0o700)
	writeTestFixture(t, paths.EngineConfigDir(), nil, 0o700)

	rootPath := paths.RootConfig()
	outPath := filepath.Join(paths.ConfigDir(), "output-null.toml")
	alphaPath := paths.EngineConfigPath("alpha")
	sock := filepath.Join(paths.RuntimeBase, "t.sock")
	rootText := "# voicego plugin CLI test config\n" +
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
	writeTestFixture(t, rootPath, []byte(rootText), 0o600)
	writeTestFixture(t, outPath, []byte("# output endpoint\nname = \"null\"\nendpoint = \"null\"\n"), 0o600)
	writeTestFixture(t, alphaPath, []byte("voice = \"en\"\n"), 0o600)

	// Use a fixed seed so the publisher key's base64 form is stable and does
	// not accidentally contain a search query substring from the test suite.
	seed := sha256.Sum256([]byte("voicego plugin cli test seed 0"))
	priv := ed25519.NewKeyFromSeed(seed[:])
	pub := priv.Public().(ed25519.PublicKey)
	const keyID = "test-key"
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	trustPath := filepath.Join(parent, "trust-key.json")
	trustData := fmt.Sprintf("{\n  \"key_id\": %q,\n  \"public_key\": %q\n}\n", keyID, pubB64)
	writeTestFixture(t, trustPath, []byte(trustData), 0o600)

	procRoot := filepath.Join(parent, "proc")
	writeTestFixture(t, procRoot, nil, 0o700)

	return &pluginTestEnv{
		t: t, parent: parent, xdg: xdg, paths: paths,
		rootPath: rootPath, alphaPath: alphaPath,
		trustKeyPath: trustPath, procRoot: procRoot,
		keyID: keyID, priv: priv, pub: pub, pubB64: pubB64,
		baseTime: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
	}
}

func (e *pluginTestEnv) now() time.Time {
	n := e.ticks.Add(1)
	return e.baseTime.Add(time.Duration(n) * time.Millisecond)
}

func writeTestFixture(t *testing.T, p string, data []byte, mode os.FileMode) {
	t.Helper()
	if data == nil {
		if err := os.MkdirAll(p, mode); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod %s: %v", p, err)
		}
		return
	}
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

func (e *pluginTestEnv) baseOptions() ctl.Options {
	return ctl.Options{
		In:        strings.NewReader(""),
		Getenv:    os.Getenv,
		Now:       e.now,
		EUID:      os.Geteuid(),
		SetEUID:   true,
		ProcRoot:  e.procRoot,
		SelfPID:   4242,
		Version:   "2.7.0",
		Global:    ctl.Global{Color: "never"},
		StdinTTY:  false,
		StdoutTTY: false,
	}
}

func (e *pluginTestEnv) runOpts(opts ctl.Options, args ...string) (int, string, string) {
	out := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}
	opts.Out = out
	opts.Err = errBuf
	if opts.In == nil {
		opts.In = strings.NewReader("")
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.Now == nil {
		opts.Now = e.now
	}
	if opts.Version == "" {
		opts.Version = "2.7.0"
	}
	code := runMain(context.Background(), append([]string{"plugin"}, args...), opts)
	return code, out.String(), errBuf.String()
}

func (e *pluginTestEnv) run(args ...string) (int, string, string) {
	return e.runOpts(e.baseOptions(), args...)
}

func (e *pluginTestEnv) bundle(spec pluginBundleSpec) (string, *pluginmgr.Manifest) {
	e.t.Helper()
	if spec.KeyID == "" {
		spec.KeyID = e.keyID
	}
	if spec.Priv == nil {
		spec.Priv = e.priv
	}
	return buildPluginBundle(e.t, e.parent, spec)
}

func (e *pluginTestEnv) catalog(cat *pluginmgr.Catalog, sign bool) string {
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
	indexPath, _, _ := writePluginCatalogFixture(e.t, dir, e.keyID, priv, cat)
	return indexPath
}

func (e *pluginTestEnv) symlink(engine string) string {
	return filepath.Join(e.paths.PluginDataDir(), "voicego-engine-"+engine)
}

func (e *pluginTestEnv) ledgerPath(engine string) string {
	return filepath.Join(e.paths.LedgerDir(), engine+".json")
}

// --- bundle and catalog fixtures -------------------------------------------

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type pluginTarFile struct {
	Name string
	Data []byte
	Mode int64
}

func writePluginTarGz(t *testing.T, outPath string, files []pluginTarFile) {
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
	writeTestFixture(t, outPath, buf.Bytes(), 0o644)
}

type pluginBundleSpec struct {
	Engine      string
	Version     string
	DisplayName string
	Description string
	Publisher   string
	Tags        []string
	Voices      []pluginmgr.ManifestVoice
	Binary      []byte
	Template    string
	Runtime     *pluginmgr.ManifestRuntime
	License     []byte
	Sign        bool
	KeyID       string
	Priv        ed25519.PrivateKey
	MinVoicego  string
	Schema      *enginehost.PluginConfigSchema
	Assets      *pluginmgr.ManifestAssets
}

func pluginDefaultBinary(engine, version string) []byte {
	return []byte("#!/bin/sh\n# voicego-engine fixture " + engine + " " + version + "\nexit 0\n")
}

func buildPluginBundle(t *testing.T, dir string, spec pluginBundleSpec) (string, *pluginmgr.Manifest) {
	t.Helper()
	if spec.Engine == "" {
		t.Fatal("bundle spec Engine is required")
	}
	if spec.Version == "" {
		t.Fatal("bundle spec Version is required")
	}
	if spec.DisplayName == "" {
		spec.DisplayName = "Test " + spec.Engine
	}
	if spec.Description == "" {
		spec.Description = "Fixture plugin " + spec.Engine
	}
	bin := spec.Binary
	if bin == nil {
		bin = pluginDefaultBinary(spec.Engine, spec.Version)
	}
	license := spec.License
	if license == nil {
		license = []byte("MIT License\n\nFixture license for " + spec.Engine + ".\n")
	}
	tpl := spec.Template
	if tpl == "" {
		tpl = "voice = \"en\"\n"
	}
	minVoicego := spec.MinVoicego
	if minVoicego == "" {
		minVoicego = "2.7.0"
	}
	publisher := spec.Publisher
	if publisher == "" {
		publisher = "Test Publisher"
	}
	tags := spec.Tags
	if tags == nil {
		tags = []string{"test"}
	}
	voices := spec.Voices
	if voices == nil {
		voices = []pluginmgr.ManifestVoice{{Name: "en", Language: "en"}}
	}
	manifest := &pluginmgr.Manifest{
		SchemaVersion:  pluginmgr.ManifestSchemaVersionV1,
		Engine:         spec.Engine,
		PluginVersion:  spec.Version,
		DisplayName:    spec.DisplayName,
		Description:    spec.Description,
		Publisher:      publisher,
		Source:         &pluginmgr.ManifestSource{URL: "https://example.test/plugins/" + spec.Engine},
		Tags:           tags,
		Runtime:        spec.Runtime,
		EngineDefaults: &pluginmgr.ManifestEngineDefaults{Load: "eager", ConfigTemplate: spec.Engine + ".toml"},
		Compatibility: &pluginmgr.ManifestCompatibility{
			EngineProtocol: &pluginmgr.EngineProtocolRange{Major: pluginmgr.ManifestHostMajor, MinMinor: 0},
			MinVoicego:     minVoicego,
		},
		Voices: &pluginmgr.ManifestVoices{
			Mode:  "enumerated",
			Items: voices,
		},
		RuntimeConfig: spec.Schema,
		Assets:        spec.Assets,
		Files:         map[string]pluginmgr.ManifestFile{},
	}
	if spec.Schema != nil || spec.Assets != nil {
		manifest.SchemaVersion = pluginmgr.ManifestSchemaVersion
	}
	var entries []pluginTarFile
	addFile := func(rel string, data []byte, mode string, bits int64) {
		manifest.Files[rel] = pluginmgr.ManifestFile{
			SHA256: sha256HexBytes(data), Size: int64(len(data)), Mode: mode,
		}
		entries = append(entries, pluginTarFile{Name: rel, Data: data, Mode: bits})
	}
	addFile(pluginmgr.EngineBinaryName(spec.Engine), bin, "0755", 0o755)
	addFile(spec.Engine+"-LICENSE.txt", license, "0644", 0o644)
	addFile(spec.Engine+".toml", []byte(tpl), "0644", 0o644)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	files := make([]pluginTarFile, 0, len(entries)+2)
	files = append(files, pluginTarFile{Name: "plugin.json", Data: manifestBytes, Mode: 0o644})
	if spec.Sign {
		if spec.Priv == nil {
			t.Fatal("signed bundle requires Priv")
		}
		sig := pluginmgr.Sign(pluginmgr.ManifestSignatureDomain, manifestBytes, spec.KeyID, spec.Priv)
		files = append(files, pluginTarFile{Name: "plugin.json.sig", Data: sig, Mode: 0o644})
	}
	files = append(files, entries...)
	if dir == "" {
		dir = t.TempDir()
	}
	bundlePath := filepath.Join(dir, spec.Engine+"-"+spec.Version+".tar.gz")
	writePluginTarGz(t, bundlePath, files)
	return bundlePath, manifest
}

func rewritePluginBundleFile(t *testing.T, bundlePath, rel string, newData []byte) string {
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
	var files []pluginTarFile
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
		files = append(files, pluginTarFile{Name: hdr.Name, Data: data, Mode: hdr.Mode})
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
	writePluginTarGz(t, outPath, files)
	return outPath
}

func buildPluginCatalog(t *testing.T, key, pubB64 string, versions map[string]string) *pluginmgr.Catalog {
	t.Helper()
	cat := &pluginmgr.Catalog{
		SchemaVersion:          pluginmgr.CatalogSchemaVersion,
		AssetContractVersion:   pluginmgr.CatalogAssetContractVersion,
		RequiresManifestSchema: pluginmgr.CatalogRequiresManifest,
		GeneratedAt:            "2026-12-22T10:00:00Z",
		Plugins:                map[string]pluginmgr.CatalogPlugin{},
	}
	cp := pluginmgr.CatalogPlugin{
		Engine:       key,
		DisplayName:  "Catalog " + key,
		Description:  "Catalog fixture " + key,
		PublisherKey: pubB64,
		SourceRepo:   "https://example.test/repo",
		Versions:     map[string]pluginmgr.CatalogVersion{},
	}
	for ver, bundlePath := range versions {
		data, err := os.ReadFile(bundlePath)
		if err != nil {
			t.Fatalf("read bundle %s: %v", bundlePath, err)
		}
		cp.Versions[ver] = pluginmgr.CatalogVersion{
			PluginVersion:  ver,
			EngineProtocol: &pluginmgr.EngineProtocolRange{Major: pluginmgr.ManifestHostMajor, MinMinor: 0},
			MinVoicego:     "2.7.0",
			Assets: []pluginmgr.CatalogAsset{{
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
	}
	cat.Plugins[key] = cp
	return cat
}

func writePluginCatalogFixture(t *testing.T, dir, keyID string, priv ed25519.PrivateKey, cat *pluginmgr.Catalog) (string, []byte, []byte) {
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
	indexPath := filepath.Join(dir, "plugin-index-v2.json")
	writeTestFixture(t, indexPath, data, 0o644)
	var sig []byte
	if priv != nil {
		sig = pluginmgr.Sign(pluginmgr.IndexSignatureDomain, data, keyID, priv)
		writeTestFixture(t, indexPath+".sig", sig, 0o644)
	}
	return indexPath, data, sig
}

// --- runtime/reload fixtures ------------------------------------------------

const (
	pluginRtPID   = 424242
	pluginRtStart = uint64(987654321)
	pluginRtBoot  = "11111111-2222-3333-4444-555555555555"
	pluginRtExe   = "/usr/bin/voicegod"
)

func pluginProcStatLine(pid int, comm string, start uint64) string {
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "S"
	fields[19] = fmt.Sprintf("%d", start)
	return fmt.Sprintf("%d (%s) %s\n", pid, comm, strings.Join(fields, " "))
}

func writePluginProcFixture(t *testing.T, procRoot string, pid int, boot, exe string, start uint64, uid int) {
	t.Helper()
	bootPath := filepath.Join(procRoot, "sys", "kernel", "random", "boot_id")
	writeTestFixture(t, filepath.Dir(bootPath), nil, 0o755)
	writeTestFixture(t, bootPath, []byte(boot+"\n"), 0o644)
	pidDir := filepath.Join(procRoot, fmt.Sprintf("%d", pid))
	if err := os.RemoveAll(pidDir); err != nil {
		t.Fatalf("remove stale pid dir: %v", err)
	}
	writeTestFixture(t, pidDir, nil, 0o755)
	if err := os.Symlink(exe, filepath.Join(pidDir, "exe")); err != nil {
		t.Fatalf("symlink exe: %v", err)
	}
	writeTestFixture(t, filepath.Join(pidDir, "stat"), []byte(pluginProcStatLine(pid, "voicegod", start)), 0o644)
	body := fmt.Sprintf("Name:\tvoicegod\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)
	writeTestFixture(t, filepath.Join(pidDir, "status"), []byte(body), 0o644)
}

func (e *pluginTestEnv) writeRuntimeFixture(t *testing.T, gen uint64) *vgruntime.RuntimeFile {
	t.Helper()
	uid := os.Geteuid()
	writePluginProcFixture(t, e.procRoot, pluginRtPID, pluginRtBoot, pluginRtExe, pluginRtStart, uid)
	rt := &vgruntime.RuntimeFile{
		SchemaVersion:  vgruntime.SchemaVersion,
		PID:            pluginRtPID,
		Exe:            pluginRtExe,
		StartTimeTicks: pluginRtStart,
		BootID:         pluginRtBoot,
		UID:            uid,
		ConfigPath:     e.rootPath,
		ConfigDigest:   "sha256:0000",
		Generation:     gen,
		StartedAt:      e.baseTime.Add(-time.Minute),
		UpdatedAt:      e.baseTime,
		Transport:      vgruntime.Transport{UnixSocket: filepath.Join(e.parent, "rt.sock")},
		LoadedDropinDirs: []string{
			filepath.Dir(pluginmgr.PluginDropInPath(e.paths, "beta")),
		},
		SearchDirs: []string{e.paths.PluginDataDir()},
	}
	if err := vgruntime.WriteRuntimeFile(e.paths.RuntimeFile(), rt); err != nil {
		t.Fatalf("write runtime file: %v", err)
	}
	return rt
}

type pluginFakeSignaler struct {
	mu    sync.Mutex
	calls []pluginFakeSignal
	hook  func(pid int, sig syscall.Signal) error
}

type pluginFakeSignal struct {
	pid int
	sig syscall.Signal
}

func (f *pluginFakeSignaler) Signal(pid int, sig syscall.Signal) error {
	f.mu.Lock()
	f.calls = append(f.calls, pluginFakeSignal{pid: pid, sig: sig})
	hook := f.hook
	f.mu.Unlock()
	if hook != nil {
		return hook(pid, sig)
	}
	return nil
}

func (f *pluginFakeSignaler) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *pluginFakeSignaler) last(t *testing.T) pluginFakeSignal {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("no signal sent")
	}
	return f.calls[len(f.calls)-1]
}

func (e *pluginTestEnv) reloadHook(t *testing.T, rt *vgruntime.RuntimeFile, outcome string) func(int, syscall.Signal) error {
	return func(pid int, sig syscall.Signal) error {
		if pid != rt.PID {
			return fmt.Errorf("unexpected pid %d (want %d)", pid, rt.PID)
		}
		if sig != syscall.SIGHUP {
			return fmt.Errorf("unexpected signal %v", sig)
		}
		gen := rt.Generation + 1
		updated := *rt
		updated.Generation = gen
		now := time.Now().UTC()
		rec := &vgruntime.ReloadRecord{
			Generation:  gen,
			RequestedAt: now,
			FinishedAt:  now,
			Outcome:     outcome,
			MTLS:        vgruntime.MTLSReload{Outcome: vgruntime.MTLSOutcomeDisabled},
		}
		if outcome == vgruntime.OutcomeRejected {
			rec.Errors = []vgruntime.Diagnostic{{Path: e.rootPath, Message: "rejected for test"}}
		}
		updated.LastReload = rec
		if err := vgruntime.WriteRuntimeFile(e.paths.RuntimeFile(), &updated); err != nil {
			return err
		}
		rt.Generation = gen
		return nil
	}
}

// --- tests ------------------------------------------------------------------

func TestPluginCLIUsageAndPolicy(t *testing.T) {
	e := newPluginTestEnv(t)

	code, out, errOut := e.run()
	if code != 2 || out != "" || !strings.Contains(errOut, "Usage: voicego plugin") {
		t.Fatalf("no verb = code %d out %q err %q", code, out, errOut)
	}
	code, out, _ = e.run("--help")
	if code != 0 || !strings.Contains(out, "Usage: voicego plugin <command>") {
		t.Fatalf("--help = code %d out %q", code, out)
	}
	code, out, _ = e.run("help")
	if code != 0 || !strings.Contains(out, "Commands:") {
		t.Fatalf("help = code %d out %q", code, out)
	}
	for _, sub := range []string{"search", "list", "info", "install", "update", "remove", "rollback"} {
		code, out, errOut = e.run(sub, "--help")
		if code != 0 || !strings.Contains(out, "usage: voicego plugin "+sub) || errOut != "" {
			t.Fatalf("%s --help = code %d out %q err %q", sub, code, out, errOut)
		}
	}
	code, _, errOut = e.run("frobnicate")
	if code != 2 || !strings.Contains(errOut, "unknown plugin command") {
		t.Fatalf("unknown verb = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("search", "--bogus")
	if code != 2 || !strings.Contains(errOut, "unknown flag --bogus") {
		t.Fatalf("unknown flag = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("search", "--color=rainbow")
	if code != 2 || !strings.Contains(errOut, "invalid --color") {
		t.Fatalf("bad color = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("search", "a", "b")
	if code != 2 || !strings.Contains(errOut, "usage: voicego plugin search") {
		t.Fatalf("search args = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("list", "extra")
	if code != 2 || !strings.Contains(errOut, "usage: voicego plugin list") {
		t.Fatalf("list args = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("info")
	if code != 2 || !strings.Contains(errOut, "usage: voicego plugin info") {
		t.Fatalf("info args = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("install")
	if code != 2 || !strings.Contains(errOut, "usage: voicego plugin install") {
		t.Fatalf("install no target = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("install", "beta", "--file", "x.tar.gz")
	if code != 2 || !strings.Contains(errOut, "either a plugin name or --file") {
		t.Fatalf("install both = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("install", "beta@1.0.0", "--version", "2.0.0")
	if code != 2 || !strings.Contains(errOut, "conflicting versions") {
		t.Fatalf("install conflict version = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("install", "beta", "--version", "notsemver")
	if code != 2 || !strings.Contains(errOut, "invalid version") {
		t.Fatalf("install bad version = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("update")
	if code != 2 || !strings.Contains(errOut, "usage: voicego plugin update") {
		t.Fatalf("update no args = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("update", "--all", "beta")
	if code != 2 || !strings.Contains(errOut, "usage: voicego plugin update") {
		t.Fatalf("update all+name = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("update", "beta", "gamma", "--version", "1.0.0")
	if code != 2 || !strings.Contains(errOut, "--version requires a single") {
		t.Fatalf("update multi version = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("update", "--all", "--version", "1.0.0")
	if code != 2 || !strings.Contains(errOut, "--version requires a single") {
		t.Fatalf("update all version = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("update", "--all", "--version", "notsemver")
	if code != 2 || !strings.Contains(errOut, "--version requires a single") {
		t.Fatalf("update all invalid version = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("install", "beta", "--wait", "0s")
	if code != 2 || !strings.Contains(errOut, "--wait duration must be positive") {
		t.Fatalf("wait zero = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("install", "beta", "--wait", "soon")
	if code != 2 || !strings.Contains(errOut, "invalid --wait duration") {
		t.Fatalf("wait bad = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("install", "beta", "--wait", "1s", "--no-wait")
	if code != 2 || !strings.Contains(errOut, "mutually exclusive") {
		t.Fatalf("wait conflict = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("remove")
	if code != 2 || !strings.Contains(errOut, "usage: voicego plugin remove") {
		t.Fatalf("remove no args = code %d err %q", code, errOut)
	}
	code, _, errOut = e.run("rollback")
	if code != 2 || !strings.Contains(errOut, "usage: voicego plugin rollback") {
		t.Fatalf("rollback no args = code %d err %q", code, errOut)
	}

	// Root is refused before any verb runs.
	rootOpts := e.baseOptions()
	rootOpts.EUID = 0
	rootOpts.SetEUID = true
	code, _, errOut = e.runOpts(rootOpts, "search")
	if code != 2 || !strings.Contains(errOut, "refusing to run plugin commands as root") {
		t.Fatalf("root refusal = code %d err %q", code, errOut)
	}

	// Global flags before the verb are accepted.
	code, out, errOut = e.run("--json", "list", "--installed")
	if code != 0 {
		t.Fatalf("leading --json list = code %d out %q err %q", code, out, errOut)
	}
	var list pluginmgr.ListResult
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("leading --json list output is not JSON: %v\n%s", err, out)
	}
}

func TestPluginCLICatalogTrustAndViews(t *testing.T) {
	e := newPluginTestEnv(t)
	beta1, _ := e.bundle(pluginBundleSpec{Engine: "beta", Version: "1.0.0", DisplayName: "Beta Engine", Sign: true})
	beta2, _ := e.bundle(pluginBundleSpec{Engine: "beta", Version: "2.0.0", DisplayName: "Beta Engine", Sign: true})
	gamma, _ := e.bundle(pluginBundleSpec{Engine: "gamma", Version: "3.0.0", DisplayName: "Gamma Engine", Sign: true})
	betaCat := buildPluginCatalog(t, "beta", e.pubB64, map[string]string{"1.0.0": beta1, "2.0.0": beta2})
	betaCat.Plugins["beta"] = pluginmgr.CatalogPlugin{
		Engine: "beta", DisplayName: "Beta Engine", Description: "Beta fixture", PublisherKey: e.pubB64,
		Versions: betaCat.Plugins["beta"].Versions,
	}
	gammaCat := buildPluginCatalog(t, "gamma", e.pubB64, map[string]string{"3.0.0": gamma})
	gammaCat.Plugins["gamma"] = pluginmgr.CatalogPlugin{
		Engine: "gamma", DisplayName: "Gamma Engine", Description: "Gamma fixture", PublisherKey: e.pubB64,
		Versions: gammaCat.Plugins["gamma"].Versions,
	}
	betaCat.Plugins["gamma"] = gammaCat.Plugins["gamma"]
	index := e.catalog(betaCat, true)

	// Custom index without an explicit trust key is a usage/policy error.
	code, _, errOut := e.run("search", "--index", index)
	if code != 2 || !strings.Contains(errOut, "trust key") {
		t.Fatalf("custom index no key = code %d err %q", code, errOut)
	}

	// Missing offline cache is an operational error and contacts no network.
	code, _, errOut = e.run("search", "beta", "--index", index, "--trust-key", e.trustKeyPath, "--offline")
	if code != 1 || !strings.Contains(errOut, "no cached catalog") {
		t.Fatalf("offline no cache = code %d err %q", code, errOut)
	}

	// Tampered catalog signature is rejected with exit 3.
	sigPath := index + ".sig"
	goodSig, err := os.ReadFile(sigPath)
	if err != nil {
		t.Fatalf("read sig: %v", err)
	}
	_, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate other key: %v", err)
	}
	indexData, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	badSig := pluginmgr.Sign(pluginmgr.IndexSignatureDomain, indexData, "other-key", priv2)
	writeTestFixture(t, sigPath, badSig, 0o644)
	code, _, errOut = e.run("search", "beta", "--index", index, "--trust-key", e.trustKeyPath)
	if code != 3 || !strings.Contains(errOut, "verify") && !strings.Contains(errOut, "signature") {
		t.Fatalf("bad catalog sig = code %d err %q", code, errOut)
	}
	writeTestFixture(t, sigPath, goodSig, 0o644)

	// Search JSON and text.
	code, out, errOut := e.run("search", "bet", "--index", index, "--trust-key", e.trustKeyPath, "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("search json = code %d err %q", code, errOut)
	}
	var sr pluginmgr.SearchResult
	if err := json.Unmarshal([]byte(out), &sr); err != nil {
		t.Fatalf("search JSON: %v\n%s", err, out)
	}
	if len(sr.Plugins) != 1 || sr.Plugins[0].Engine != "beta" || sr.Plugins[0].LatestVersion != "2.0.0" || sr.Plugins[0].Installed {
		t.Fatalf("search result = %+v", sr.Plugins)
	}
	if sr.Catalog == nil || sr.Catalog.SignedKeyID != "test-key" {
		t.Fatalf("search catalog status = %+v", sr.Catalog)
	}
	code, out, errOut = e.run("search", "beta", "--index", index, "--trust-key", e.trustKeyPath)
	if code != 0 || errOut != "" || !strings.Contains(out, "beta\tBeta Engine\t2.0.0") {
		t.Fatalf("search text = code %d out %q err %q", code, out, errOut)
	}

	// Cache exists now: offline search succeeds and is marked from_cache.
	code, out, errOut = e.run("search", "--index", index, "--trust-key", e.trustKeyPath, "--offline", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("offline cached = code %d err %q", code, errOut)
	}
	var cached pluginmgr.SearchResult
	if err := json.Unmarshal([]byte(out), &cached); err != nil {
		t.Fatalf("offline JSON: %v", err)
	}
	if cached.Catalog == nil || !cached.Catalog.FromCache {
		t.Fatalf("offline catalog status = %+v", cached.Catalog)
	}

	// list --available shows catalog entries.
	code, out, errOut = e.run("list", "--available", "--index", index, "--trust-key", e.trustKeyPath, "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("list available = code %d err %q", code, errOut)
	}
	var lr pluginmgr.ListResult
	if err := json.Unmarshal([]byte(out), &lr); err != nil {
		t.Fatalf("list JSON: %v\n%s", err, out)
	}
	found := map[string]bool{}
	for _, p := range lr.Plugins {
		found[p.Engine] = true
	}
	if !found["alpha"] || !found["beta"] || !found["gamma"] {
		t.Fatalf("available list engines = %v", found)
	}

	// Install beta 1.0.0 from catalog, then verify search shows an update and
	// info describes the installed plugin.
	code, out, errOut = e.run("install", "beta", "--version", "1.0.0", "--index", index, "--trust-key", e.trustKeyPath, "--no-check", "--no-reload", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("install beta = code %d out %q err %q", code, out, errOut)
	}
	var op pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &op); err != nil {
		t.Fatalf("install JSON: %v\n%s", err, out)
	}
	if op.Action != "install" || op.Engine != "beta" || op.Version != "1.0.0" || !op.Changed {
		t.Fatalf("install result = %+v", op)
	}
	if op.Reload == nil || !op.Reload.Skipped || !strings.Contains(op.Reload.Reason, "--no-reload") {
		t.Fatalf("install reload = %+v", op.Reload)
	}
	if _, err := os.Lstat(e.symlink("beta")); err != nil {
		t.Fatalf("beta symlink missing: %v", err)
	}
	if _, err := os.Stat(e.ledgerPath("beta")); err != nil {
		t.Fatalf("beta ledger missing: %v", err)
	}

	code, out, errOut = e.run("search", "beta", "--index", index, "--trust-key", e.trustKeyPath, "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("search after install = code %d err %q", code, errOut)
	}
	var sr2 pluginmgr.SearchResult
	if err := json.Unmarshal([]byte(out), &sr2); err != nil {
		t.Fatalf("search JSON: %v", err)
	}
	if len(sr2.Plugins) != 1 || !sr2.Plugins[0].Installed || sr2.Plugins[0].InstalledVersion != "1.0.0" || !sr2.Plugins[0].UpgradeAvailable || sr2.Plugins[0].LatestVersion != "2.0.0" {
		t.Fatalf("search after install = %+v", sr2.Plugins)
	}

	code, out, errOut = e.run("info", "beta", "--index", index, "--trust-key", e.trustKeyPath, "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("info beta = code %d err %q", code, errOut)
	}
	var ir pluginmgr.InfoResult
	if err := json.Unmarshal([]byte(out), &ir); err != nil {
		t.Fatalf("info JSON: %v\n%s", err, out)
	}
	if ir.Engine != "beta" || !ir.Installed || ir.ActiveVersion != "1.0.0" || ir.Manifest == nil || !ir.Manifest.Verified || ir.Config == nil || !ir.Config.DropInExists {
		t.Fatalf("info result = %+v", ir)
	}

	// Info by catalog-only display name and text output.
	code, out, errOut = e.run("info", "Gamma Engine", "--index", index, "--trust-key", e.trustKeyPath)
	if code != 0 || errOut != "" || !strings.Contains(out, "Engine: gamma") || !strings.Contains(out, "Installed: no") {
		t.Fatalf("info gamma text = code %d out %q err %q", code, out, errOut)
	}
	code, _, errOut = e.run("info", "does-not-exist", "--index", index, "--trust-key", e.trustKeyPath)
	if code != 3 || !strings.Contains(errOut, "not found") {
		t.Fatalf("info unknown = code %d err %q", code, errOut)
	}
}

func TestPluginCLILocalInstallAndConfirmation(t *testing.T) {
	e := newPluginTestEnv(t)
	signed, _ := e.bundle(pluginBundleSpec{Engine: "delta", Version: "1.2.3", Sign: true})

	// Dry run reports a plan and leaves plugin state untouched.
	code, out, errOut := e.run("install", "--file", signed, "--trust-key", e.trustKeyPath, "--no-check", "--dry-run", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("dry-run install = code %d out %q err %q", code, out, errOut)
	}
	var dry pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &dry); err != nil {
		t.Fatalf("dry-run JSON: %v\n%s", err, out)
	}
	if !dry.DryRun || dry.Plan == nil || dry.Plan.Engine != "delta" || dry.Plan.Version != "1.2.3" {
		t.Fatalf("dry-run result = %+v", dry)
	}
	if _, err := os.Lstat(e.symlink("delta")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run created symlink: %v", err)
	}

	// Wrong trust key fails signature verification without side effects.
	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate other key: %v", err)
	}
	wrongTrust := filepath.Join(e.parent, "wrong-trust.json")
	writeTestFixture(t, wrongTrust, []byte(fmt.Sprintf("{\"key_id\":\"test-key\",\"public_key\":%q}\n", base64.StdEncoding.EncodeToString(otherPub))), 0o600)
	code, _, errOut = e.run("install", "--file", signed, "--trust-key", wrongTrust, "--no-check", "--no-reload")
	if code != 3 || !strings.Contains(errOut, "verify") && !strings.Contains(errOut, "signature") && !strings.Contains(errOut, "key") {
		t.Fatalf("wrong trust key = code %d err %q", code, errOut)
	}
	if _, err := os.Lstat(e.symlink("delta")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrong key created symlink: %v", err)
	}

	// Tampered binary keeps the valid manifest signature but fails file hash
	// verification (exit 3).
	tampered := rewritePluginBundleFile(t, signed, pluginmgr.EngineBinaryName("delta"), []byte("#!/bin/sh\nexit 1\n"))
	code, _, errOut = e.run("install", "--file", tampered, "--trust-key", e.trustKeyPath, "--no-check", "--no-reload")
	if code != 3 || !strings.Contains(errOut, "does not match") && !strings.Contains(errOut, "sha256") {
		t.Fatalf("tampered bundle = code %d err %q", code, errOut)
	}

	// Signed install succeeds.
	code, out, errOut = e.run("install", "--file", signed, "--trust-key", e.trustKeyPath, "--no-check", "--no-reload", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("local install = code %d out %q err %q", code, out, errOut)
	}
	var op pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &op); err != nil {
		t.Fatalf("install JSON: %v\n%s", err, out)
	}
	if op.Action != "install" || op.Engine != "delta" || op.Version != "1.2.3" || op.Sources == nil || op.Sources.Kind != "local-file" {
		t.Fatalf("install result = %+v", op)
	}

	// Reinstall without update is a conflict (exit 5).
	code, out, errOut = e.run("install", "--file", signed, "--trust-key", e.trustKeyPath, "--no-check", "--no-reload")
	if code != 5 || out != "" || !strings.Contains(errOut, "already installed") {
		t.Fatalf("reinstall = code %d out %q err %q", code, out, errOut)
	}

	// Unsigned bundle is rejected unless --allow-unsigned is explicit.
	unsigned, _ := e.bundle(pluginBundleSpec{Engine: "epsilon", Version: "1.0.0", Sign: false})
	code, _, errOut = e.run("install", "--file", unsigned, "--trust-key", e.trustKeyPath, "--no-check", "--no-reload")
	if code != 3 || !strings.Contains(errOut, "--allow-unsigned") {
		t.Fatalf("unsigned rejected = code %d err %q", code, errOut)
	}
	if _, err := os.Lstat(e.symlink("epsilon")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsigned rejected created symlink: %v", err)
	}

	// In a TTY, declining the unsigned confirmation aborts with exit 1 and
	// prints no error line.
	ttyOpts := e.baseOptions()
	ttyOpts.StdinTTY = true
	ttyOpts.StdoutTTY = true
	ttyOpts.In = strings.NewReader("n\n")
	code, out, errOut = e.runOpts(ttyOpts, "install", "--file", unsigned, "--trust-key", e.trustKeyPath, "--allow-unsigned", "--no-check", "--no-reload")
	if code != 1 || !strings.Contains(out, "aborted") || errOut != "" {
		t.Fatalf("unsigned declined = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Lstat(e.symlink("epsilon")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("declined created symlink: %v", err)
	}

	// Non-TTY with --allow-unsigned proceeds explicitly and is recorded as
	// unsigned.
	code, out, errOut = e.run("install", "--file", unsigned, "--trust-key", e.trustKeyPath, "--allow-unsigned", "--no-check", "--no-reload", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("unsigned allowed = code %d out %q err %q", code, out, errOut)
	}
	var uop pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &uop); err != nil {
		t.Fatalf("unsigned JSON: %v\n%s", err, out)
	}
	if !uop.Changed || uop.Engine != "epsilon" {
		t.Fatalf("unsigned result = %+v", uop)
	}
	ledger, ok, err := pluginmgr.LoadLedger(e.paths, "epsilon")
	if err != nil || !ok {
		t.Fatalf("load epsilon ledger: ok=%v err=%v", ok, err)
	}
	if rec := ledger.Versions["1.0.0"]; rec == nil || rec.Signed {
		t.Fatalf("epsilon version record = %+v", rec)
	}

	// --allow-unsigned confirmed on a TTY proceeds.
	ttyOpts = e.baseOptions()
	ttyOpts.StdinTTY = true
	ttyOpts.StdoutTTY = true
	ttyOpts.In = strings.NewReader("y\n")
	unsignedZeta, _ := e.bundle(pluginBundleSpec{Engine: "zeta", Version: "1.0.0", Sign: false})
	code, out, errOut = e.runOpts(ttyOpts, "install", "--file", unsignedZeta, "--trust-key", e.trustKeyPath, "--allow-unsigned", "--no-check", "--no-reload", "--json")
	if code != 0 {
		t.Fatalf("unsigned tty accepted = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Lstat(e.symlink("zeta")); err != nil {
		t.Fatalf("zeta symlink missing: %v", err)
	}
}

func TestPluginCLILifecycle(t *testing.T) {
	e := newPluginTestEnv(t)
	beta1, _ := e.bundle(pluginBundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	beta2, _ := e.bundle(pluginBundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	gamma1, _ := e.bundle(pluginBundleSpec{Engine: "gamma", Version: "1.0.0", Sign: true})
	gamma2, _ := e.bundle(pluginBundleSpec{Engine: "gamma", Version: "2.0.0", Sign: true})
	cat := buildPluginCatalog(t, "beta", e.pubB64, map[string]string{"1.0.0": beta1, "2.0.0": beta2})
	cat.Plugins["gamma"] = buildPluginCatalog(t, "gamma", e.pubB64, map[string]string{"1.0.0": gamma1, "2.0.0": gamma2}).Plugins["gamma"]
	index := e.catalog(cat, true)
	idxArgs := []string{"--index", index, "--trust-key", e.trustKeyPath}

	install := func(engine, version string) {
		t.Helper()
		args := append([]string{"install", engine, "--version", version, "--no-check", "--no-reload", "--json"}, idxArgs...)
		code, out, errOut := e.run(args...)
		if code != 0 {
			t.Fatalf("install %s %s = code %d out %q err %q", engine, version, code, out, errOut)
		}
	}
	install("beta", "1.0.0")
	install("gamma", "1.0.0")

	// update --check reports available updates without changing state.
	code, out, errOut := e.run(append([]string{"update", "beta", "--check", "--json"}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("update --check = code %d err %q", code, errOut)
	}
	var checkBatch UpdateBatchResult
	if err := json.Unmarshal([]byte(out), &checkBatch); err != nil {
		t.Fatalf("update check JSON: %v\n%s", err, out)
	}
	if len(checkBatch.Results) != 1 || checkBatch.Results[0].Action != "update-available" || !checkBatch.Results[0].Available || checkBatch.Changed != 0 {
		t.Fatalf("update check batch = %+v", checkBatch)
	}
	if target, err := os.Readlink(e.symlink("beta")); err != nil || target != "beta/1.0.0/voicego-engine-beta" {
		t.Fatalf("beta symlink after check = %q err %v", target, err)
	}

	// update beta --dry-run leaves the active version unchanged.
	code, out, errOut = e.run(append([]string{"update", "beta", "--dry-run", "--json"}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("update dry-run = code %d err %q", code, errOut)
	}
	var dryBatch UpdateBatchResult
	if err := json.Unmarshal([]byte(out), &dryBatch); err != nil {
		t.Fatalf("update dry-run JSON: %v\n%s", err, out)
	}
	if len(dryBatch.Results) != 1 || !dryBatch.Results[0].DryRun || dryBatch.Changed != 0 {
		t.Fatalf("update dry-run batch = %+v", dryBatch)
	}

	// Real update to 2.0.0.
	code, out, errOut = e.run(append([]string{"update", "beta", "--no-check", "--no-reload", "--json"}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("update beta = code %d out %q err %q", code, out, errOut)
	}
	var updBatch UpdateBatchResult
	if err := json.Unmarshal([]byte(out), &updBatch); err != nil {
		t.Fatalf("update JSON: %v\n%s", err, out)
	}
	if len(updBatch.Results) != 1 || updBatch.Results[0].Action != "updated" || !updBatch.Results[0].Changed || updBatch.Results[0].Version != "2.0.0" || updBatch.Changed != 1 {
		t.Fatalf("update batch = %+v", updBatch)
	}
	ledger, ok, err := pluginmgr.LoadLedger(e.paths, "beta")
	if err != nil || !ok || ledger.Active != "2.0.0" || ledger.Previous != "1.0.0" {
		t.Fatalf("beta ledger after update = %+v ok=%v err=%v", ledger, ok, err)
	}

	// Rollback to 1.0.0.
	code, out, errOut = e.run("rollback", "beta", "--no-check", "--no-reload", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("rollback beta = code %d out %q err %q", code, out, errOut)
	}
	var rb pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &rb); err != nil {
		t.Fatalf("rollback JSON: %v\n%s", err, out)
	}
	if rb.Action != "rolled-back" || rb.Version != "1.0.0" || rb.PreviousVersion != "2.0.0" {
		t.Fatalf("rollback result = %+v", rb)
	}
	if target, err := os.Readlink(e.symlink("beta")); err != nil || target != "beta/1.0.0/voicego-engine-beta" {
		t.Fatalf("beta symlink after rollback = %q err %v", target, err)
	}

	// Rollback with no previous version conflicts (exit 5).
	code, _, errOut = e.run("rollback", "gamma", "--no-check", "--no-reload")
	if code != 5 || !strings.Contains(errOut, "previous") {
		t.Fatalf("rollback gamma no previous = code %d err %q", code, errOut)
	}

	// Batch update --all updates both beta (rolled back to 1.0.0) and gamma.
	code, out, errOut = e.run(append([]string{"update", "--all", "--no-check", "--no-reload", "--json"}, idxArgs...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("update --all = code %d out %q err %q", code, out, errOut)
	}
	var allBatch UpdateBatchResult
	if err := json.Unmarshal([]byte(out), &allBatch); err != nil {
		t.Fatalf("update --all JSON: %v\n%s", err, out)
	}
	if len(allBatch.Results) != 2 || allBatch.Changed != 2 {
		t.Fatalf("update --all batch = %+v", allBatch)
	}
	byEngine := map[string]*pluginmgr.OperationResult{}
	for _, r := range allBatch.Results {
		byEngine[r.Engine] = r
	}
	if byEngine["gamma"] == nil || byEngine["gamma"].Version != "2.0.0" || byEngine["beta"] == nil || byEngine["beta"].Action != "updated" || byEngine["beta"].Version != "2.0.0" {
		t.Fatalf("update --all results = %+v", allBatch.Results)
	}

	// Unknown plugin in update is reported per-name and exits nonzero.
	code, out, errOut = e.run(append([]string{"update", "missing", "--no-check", "--no-reload", "--json"}, idxArgs...)...)
	if code == 0 {
		t.Fatalf("update missing succeeded: %s", out)
	}
	var failBatch UpdateBatchResult
	if err := json.Unmarshal([]byte(out), &failBatch); err != nil {
		t.Fatalf("update missing JSON: %v\n%s", err, out)
	}
	if len(failBatch.Failed) != 1 || failBatch.Failed[0].Name != "missing" || failBatch.Failed[0].ExitCode != 5 || errOut != "" {
		t.Fatalf("update missing batch = %+v err %q", failBatch, errOut)
	}
	code, _, errOut = e.run(append([]string{"update", "missing", "--no-check", "--no-reload"}, idxArgs...)...)
	if code != 5 || !strings.Contains(errOut, "missing") || !strings.Contains(errOut, "not installed") {
		t.Fatalf("update missing text = code %d err %q", code, errOut)
	}

	// Remove beta keeps engine config and moves versions to trash.
	betaConfig := e.paths.EngineConfigPath("beta")
	code, out, errOut = e.run("remove", "beta", "--no-reload", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("remove beta = code %d out %q err %q", code, out, errOut)
	}
	var rem pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &rem); err != nil {
		t.Fatalf("remove JSON: %v\n%s", err, out)
	}
	if rem.Action != "remove" || rem.Engine != "beta" || !rem.Changed || rem.Message != "removed beta (2.0.0)" {
		t.Fatalf("remove result = %+v", rem)
	}
	if _, err := os.Lstat(e.symlink("beta")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("beta symlink still present after remove: %v", err)
	}
	if _, err := os.Stat(e.ledgerPath("beta")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("beta ledger still present after remove: %v", err)
	}
	if _, err := os.Stat(betaConfig); err != nil {
		t.Fatalf("beta config removed without --purge: %v", err)
	}
	trashEntries, err := os.ReadDir(filepath.Join(e.paths.PluginDataDir(), ".trash"))
	if err != nil || len(trashEntries) != 1 {
		t.Fatalf("trash entries = %v err %v", trashEntries, err)
	}
	if _, err := os.Stat(filepath.Join(e.paths.PluginDataDir(), ".trash", trashEntries[0].Name(), "trash.json")); err != nil {
		t.Fatalf("trash marker missing: %v", err)
	}

	// Uninstall alias works for gamma without --purge.
	code, out, errOut = e.run("uninstall", "gamma", "--no-reload")
	if code != 0 || errOut != "" || !strings.Contains(out, "removed gamma (2.0.0)") {
		t.Fatalf("uninstall gamma = code %d out %q err %q", code, out, errOut)
	}

	// Purge in non-interactive mode requires --yes or --force.
	install("beta", "1.0.0")
	code, _, errOut = e.run("remove", "beta", "--purge", "--no-reload")
	if code != 2 || !strings.Contains(errOut, "--yes or --force is required for --purge") {
		t.Fatalf("purge non-tty no yes = code %d err %q", code, errOut)
	}

	// Modified config cannot be purged without --force.
	writeTestFixture(t, betaConfig, []byte("voice = \"de\"\n"), 0o600)
	code, _, errOut = e.run("remove", "beta", "--purge", "--yes", "--no-reload")
	if code != 5 || !strings.Contains(errOut, "modified since install") {
		t.Fatalf("purge modified config = code %d err %q", code, errOut)
	}

	// TTY decline aborts purge without changes.
	ttyOpts := e.baseOptions()
	ttyOpts.StdinTTY = true
	ttyOpts.StdoutTTY = true
	ttyOpts.In = strings.NewReader("n\n")
	code, out, errOut = e.runOpts(ttyOpts, "remove", "beta", "--purge", "--no-reload")
	if code != 1 || !strings.Contains(out, "aborted") || errOut != "" {
		t.Fatalf("purge declined = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Lstat(e.symlink("beta")); err != nil {
		t.Fatalf("declined purge removed beta: %v", err)
	}

	// --force --yes purges config and trash.
	code, out, errOut = e.run("remove", "beta", "--purge", "--force", "--yes", "--no-reload", "--json")
	if code != 0 {
		t.Fatalf("purge forced = code %d out %q err %q", code, out, errOut)
	}
	var purge pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &purge); err != nil {
		t.Fatalf("purge JSON: %v\n%s", err, out)
	}
	if purge.Message != "removed beta (1.0.0) and deleted engine config" {
		t.Fatalf("purge message = %q", purge.Message)
	}
	if _, err := os.Stat(betaConfig); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("beta config exists after purge: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Join(e.paths.PluginDataDir(), ".trash")); err == nil && len(entries) != 0 {
		t.Fatalf("trash not cleaned after purge: %v", entries)
	}
}

func TestPluginCLIReloadWithFakeRuntime(t *testing.T) {
	e := newPluginTestEnv(t)
	beta, _ := e.bundle(pluginBundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	gamma1, _ := e.bundle(pluginBundleSpec{Engine: "gamma", Version: "1.0.0", Sign: true})
	delta1, _ := e.bundle(pluginBundleSpec{Engine: "delta", Version: "1.0.0", Sign: true})
	cat := buildPluginCatalog(t, "beta", e.pubB64, map[string]string{"1.0.0": beta})
	cat.Plugins["gamma"] = buildPluginCatalog(t, "gamma", e.pubB64, map[string]string{"1.0.0": gamma1}).Plugins["gamma"]
	cat.Plugins["delta"] = buildPluginCatalog(t, "delta", e.pubB64, map[string]string{"1.0.0": delta1}).Plugins["delta"]
	index := e.catalog(cat, true)

	// No daemon runtime: reload is skipped cleanly and the install succeeds.
	code, out, errOut := e.run("install", "beta", "--index", index, "--trust-key", e.trustKeyPath, "--no-check", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("install without daemon = code %d out %q err %q", code, out, errOut)
	}
	var noDaemon pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &noDaemon); err != nil {
		t.Fatalf("install JSON: %v\n%s", err, out)
	}
	if noDaemon.Reload == nil || !noDaemon.Reload.Skipped || noDaemon.Reload.Reason != "daemon is not running" || noDaemon.Reload.ExitCode != 0 {
		t.Fatalf("no-daemon reload = %+v", noDaemon.Reload)
	}

	// Verified daemon runtime with an accepted reload.
	rt := e.writeRuntimeFixture(t, 1)
	sig := &pluginFakeSignaler{}
	sig.hook = e.reloadHook(t, rt, vgruntime.OutcomeAccepted)
	opts := e.baseOptions()
	opts.Signaler = sig
	code, out, errOut = e.runOpts(opts, "install", "gamma", "--index", index, "--trust-key", e.trustKeyPath, "--no-check", "--wait", "2s", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("install accepted reload = code %d out %q err %q", code, out, errOut)
	}
	var accepted pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &accepted); err != nil {
		t.Fatalf("accepted JSON: %v\n%s", err, out)
	}
	if accepted.Reload == nil || !accepted.Reload.Attempted || accepted.Reload.ExitCode != 0 || accepted.Reload.Reason != "daemon reloaded" {
		t.Fatalf("accepted reload = %+v", accepted.Reload)
	}
	if accepted.Reload.Result == nil || accepted.Reload.Result.Record == nil || accepted.Reload.Result.Record.Outcome != vgruntime.OutcomeAccepted {
		t.Fatalf("accepted reload result = %+v", accepted.Reload.Result)
	}
	if sig.count() != 1 {
		t.Fatalf("signals sent = %d, want 1", sig.count())
	}
	if call := sig.last(t); call.pid != pluginRtPID || call.sig != syscall.SIGHUP {
		t.Fatalf("signal call = %+v", call)
	}
	if rt.Generation != 2 {
		t.Fatalf("runtime generation = %d, want 2", rt.Generation)
	}

	// Rejected reload: files stay committed, JSON is still valid on stdout,
	// exit code is 3, and nothing extra is printed to stderr.
	sig.hook = e.reloadHook(t, rt, vgruntime.OutcomeRejected)
	code, out, errOut = e.runOpts(opts, "install", "delta", "--index", index, "--trust-key", e.trustKeyPath, "--no-check", "--wait", "2s", "--json")
	if code != 3 || errOut != "" {
		t.Fatalf("install rejected reload = code %d out %q err %q", code, out, errOut)
	}
	var rejected pluginmgr.OperationResult
	if err := json.Unmarshal([]byte(out), &rejected); err != nil {
		t.Fatalf("rejected JSON: %v\n%s", err, out)
	}
	if rejected.Reload == nil || !rejected.Reload.Attempted || rejected.Reload.ExitCode != 3 || rejected.Reload.Result == nil || rejected.Reload.Result.Record == nil || rejected.Reload.Result.Record.Outcome != vgruntime.OutcomeRejected {
		t.Fatalf("rejected reload = %+v", rejected.Reload)
	}
	if _, err := os.Lstat(e.symlink("delta")); err != nil {
		t.Fatalf("rejected reload did not commit delta: %v", err)
	}

	// Text mode reports a rejected reload without bracketing error lines and
	// keeps exit 3.
	beta2, _ := e.bundle(pluginBundleSpec{Engine: "beta", Version: "2.0.0", Sign: true})
	cat.Plugins["beta"].Versions["2.0.0"] = pluginmgr.CatalogVersion{
		PluginVersion:  "2.0.0",
		EngineProtocol: &pluginmgr.EngineProtocolRange{Major: pluginmgr.ManifestHostMajor},
		MinVoicego:     "2.7.0",
		Assets: []pluginmgr.CatalogAsset{{
			Variant: "bundled", OS: runtime.GOOS, Arch: runtime.GOARCH,
			URL: "file://" + beta2, SHA256: sha256HexBytes(mustReadFile(t, beta2)), Size: int64(len(mustReadFile(t, beta2))), Format: "tar.gz",
			HostRequirements: &hostcompat.HostRequirements{OS: runtime.GOOS, Arch: runtime.GOARCH},
		}},
	}
	index2 := e.catalog(cat, true)
	code, out, errOut = e.runOpts(opts, "update", "beta", "--index", index2, "--trust-key", e.trustKeyPath, "--no-check", "--wait", "2s")
	if code != 3 || !strings.Contains(out, "updated beta 1.0.0 -> 2.0.0") || !strings.Contains(out, "reload: reload rejected") {
		t.Fatalf("update rejected text = code %d out %q err %q", code, out, errOut)
	}
	if strings.Contains(out, "error: exit 3") || strings.Contains(errOut, "error: exit 3") {
		t.Fatalf("rejected text leaked exit error: out %q err %q", out, errOut)
	}

	// --no-reload never signals even with a verified daemon.
	before := sig.count()
	epsilon1, _ := e.bundle(pluginBundleSpec{Engine: "epsilon", Version: "1.0.0", Sign: true})
	code, out, errOut = e.runOpts(opts, "install", "--file", epsilon1, "--trust-key", e.trustKeyPath, "--no-check", "--no-reload")
	if code != 0 || errOut != "" || !strings.Contains(out, "reload skipped: --no-reload") {
		t.Fatalf("install --no-reload = code %d out %q err %q", code, out, errOut)
	}
	if sig.count() != before {
		t.Fatalf("--no-reload sent a signal")
	}
}

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}

func hasRawTerminalControl(s string, allowLayout bool) bool {
	for _, r := range s {
		if allowLayout && (r == '\n' || r == '\t') {
			continue
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	return false
}

func TestSanitizeTerminalText(t *testing.T) {
	format := "\u061c\u200b\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2060\u2061\u2062\u2063\u2064\u2066\u2067\u2068\u2069\ufeff"
	in := "ok привет \x1b[31mred\x1b[0m \x1b]0;title\x07 \x00\x7f\u009b2J\u009d0;x\u0085\n\r\t" + string([]byte{0xff}) + "A" + format
	got := sanitizeTerminalText(in)
	if !utf8.ValidString(got) {
		t.Fatalf("sanitized text is not valid UTF-8: %q", got)
	}
	if hasRawTerminalControl(got, false) {
		t.Fatalf("sanitized text still contains raw controls: %q", got)
	}
	if strings.IndexByte(got, 0xff) >= 0 {
		t.Fatalf("sanitized text still contains invalid byte: %q", got)
	}
	for _, want := range []string{
		"ok привет ",
		`\x1b[31mred\x1b[0m`,
		`\x1b]0;title\x07`,
		`\x00`, `\x7f`, `\u009b2J`, `\u009d0;x`, `\u0085`,
		`\u061c`, `\u200b`, `\u200e`, `\u200f`,
		`\u202a`, `\u202b`, `\u202c`, `\u202d`, `\u202e`,
		`\u2060`, `\u2061`, `\u2062`, `\u2063`, `\u2064`,
		`\u2066`, `\u2067`, `\u2068`, `\u2069`, `\ufeff`,
		`\n`, `\r`, `\t`, `\xffA`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("sanitized text %q missing %q", got, want)
		}
	}
}

func TestPluginCLITextSanitizesUntrustedMetadata(t *testing.T) {
	e := newPluginTestEnv(t)
	evilName := "EvilName\x1b[31mRed\x1b[0m\u202eRLO\u2066LRI\u2069PDI\tTAIL\nFAKE\u200b"
	evilDesc := "Desc\x1b]0;TITLE\x07\u009b2J\u200f"
	evilPub := "Publisher\u009d0;PWN\x7f\u061c"
	evilTag := "tag\x1b[1mBOLD\x1b[0m\u2060"
	evilVoice := "voice\nFAKE\x1b[32mGreen\x1b[0m\ufeff"
	evilReq := "lib\x07\u202d"
	bundlePath, _ := e.bundle(pluginBundleSpec{
		Engine: "beta", Version: "1.0.0", DisplayName: evilName, Description: evilDesc,
		Publisher: evilPub, Tags: []string{evilTag},
		Voices: []pluginmgr.ManifestVoice{{Name: evilVoice, Language: "en", Requires: []string{evilReq}}},
		Sign:   true,
	})
	cat := buildPluginCatalog(t, "beta", e.pubB64, map[string]string{"1.0.0": bundlePath})
	cp := cat.Plugins["beta"]
	cp.DisplayName, cp.Description, cp.Tags = evilName, evilDesc, []string{evilTag}
	cat.Plugins["beta"] = cp
	index := e.catalog(cat, true)

	// Text search: controls are escaped, structural tabs/newlines stay intact.
	code, out, errOut := e.run("search", "beta", "--index", index, "--trust-key", e.trustKeyPath)
	if code != 0 || errOut != "" {
		t.Fatalf("search text = code %d out %q err %q", code, out, errOut)
	}
	if hasRawTerminalControl(out, true) {
		t.Fatalf("search text leaked raw controls: %q", out)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) < 2 || strings.Count(lines[0], "\t") != 3 {
		t.Fatalf("search output layout changed: %q", out)
	}
	if !strings.Contains(out, `\x1b[31mRed\x1b[0m\u202eRLO\u2066LRI\u2069PDI\tTAIL\nFAKE\u200b`) {
		t.Fatalf("search text did not escape display name: %q", out)
	}

	// JSON output remains valid JSON and preserves the values as data.
	code, out, errOut = e.run("search", "beta", "--index", index, "--trust-key", e.trustKeyPath, "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("search json = code %d err %q", code, errOut)
	}
	var sr pluginmgr.SearchResult
	if err := json.Unmarshal([]byte(out), &sr); err != nil {
		t.Fatalf("search JSON: %v", err)
	}
	if len(sr.Plugins) != 1 || sr.Plugins[0].DisplayName != evilName || sr.Plugins[0].Description != evilDesc {
		t.Fatalf("search JSON fields = %+v", sr.Plugins)
	}
	if strings.Contains(out, "\x1b") {
		t.Fatalf("search JSON contains raw ESC: %q", out)
	}

	// Install via catalog, then inspect list and info text output.
	code, out, errOut = e.run("install", "beta", "--index", index, "--trust-key", e.trustKeyPath, "--no-check", "--no-reload", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("install beta = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = e.run("list", "--installed", "--index", index, "--trust-key", e.trustKeyPath)
	if code != 0 || errOut != "" {
		t.Fatalf("list text = code %d out %q err %q", code, out, errOut)
	}
	if hasRawTerminalControl(out, true) {
		t.Fatalf("list text leaked raw controls: %q", out)
	}
	if !strings.Contains(out, `\x1b[31mRed\x1b[0m\u202eRLO\u2066LRI\u2069PDI\tTAIL\nFAKE\u200b`) {
		t.Fatalf("list text did not escape display name: %q", out)
	}
	code, out, errOut = e.run("info", "beta", "--index", index, "--trust-key", e.trustKeyPath)
	if code != 0 || errOut != "" {
		t.Fatalf("info text = code %d out %q err %q", code, out, errOut)
	}
	if hasRawTerminalControl(out, true) {
		t.Fatalf("info text leaked raw controls: %q", out)
	}
	for _, want := range []string{
		`Name: EvilName\x1b[31mRed\x1b[0m\u202eRLO\u2066LRI\u2069PDI\tTAIL\nFAKE\u200b`,
		`Description: Desc\x1b]0;TITLE\x07\u009b2J\u200f`,
		`Publisher: Publisher\u009d0;PWN\x7f\u061c`,
		`Tags: tag\x1b[1mBOLD\x1b[0m\u2060`,
		`Declared voices: voice\nFAKE\x1b[32mGreen\x1b[0m\ufeff [en] (requires lib\x07\u202d)`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("info text missing escaped %q:\n%q", want, out)
		}
	}
}

func TestPluginCLITextSanitizesErrorsAndDiagnostics(t *testing.T) {
	evil := "evil\x1b[31mRed\x1b]0;PWN\x07\u009b2J\u009d0;x\x7f\nnext"
	escaped := `evil\x1b[31mRed\x1b]0;PWN\x07\u009b2J\u009d0;x\x7f\nnext`
	out := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}
	c := &pluginCLI{ctx: context.Background(), opts: ctl.Options{
		Out: out, Err: errBuf, Global: ctl.Global{Color: "never"},
	}}
	reportErr := &configedit.Error{
		Code: configedit.ExitValidation, Op: "test", Msg: "bad " + evil,
		Diagnostics: []configedit.Diagnostic{{Severity: configedit.SeverityWarning, Message: "diag " + evil}},
	}
	if code := c.reportError(reportErr); code != configedit.ExitValidation {
		t.Fatalf("reportError code = %d", code)
	}
	if hasRawTerminalControl(errBuf.String(), true) {
		t.Fatalf("reportError leaked raw controls: %q", errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "warning: diag "+escaped) || !strings.Contains(errBuf.String(), "error: test: bad "+escaped) {
		t.Fatalf("reportError output = %q", errBuf.String())
	}

	// Trusted color styling is preserved while payload escapes are escaped.
	out.Reset()
	errBuf.Reset()
	c.opts.Global.Color = "always"
	c.opts.StdoutTTY = true
	if code := c.reportError(reportErr); code != configedit.ExitValidation {
		t.Fatalf("colored reportError code = %d", code)
	}
	styled := errBuf.String()
	if !strings.Contains(styled, "\x1b[33mwarning: diag "+escaped+"\x1b[0m") ||
		!strings.Contains(styled, "\x1b[31merror: test: bad "+escaped+"\x1b[0m") {
		t.Fatalf("colored reportError output = %q", styled)
	}
	if strings.Count(styled, "\x1b") != 4 {
		t.Fatalf("colored reportError leaked payload ESC: %q", styled)
	}

	c.opts.Global.Color = "never"
	c.opts.StdoutTTY = false

	// Dry-run plan, recovery, message and warning text.
	out.Reset()
	errBuf.Reset()
	c.printOperation(&pluginmgr.OperationResult{
		Action: "install", Engine: "alpha", Message: "installed " + evil,
		Warnings: []string{"warn " + evil},
		Recovery: []pluginmgr.RecoveryEvent{{Detail: "recovered " + evil}},
		DryRun:   true,
		Plan: &pluginmgr.DryRunPlan{
			VersionDir: evil, SymlinkTarget: evil, DropInPath: evil, ConfigPath: evil, TrashDir: evil,
		},
	})
	if hasRawTerminalControl(out.String(), true) || hasRawTerminalControl(errBuf.String(), true) {
		t.Fatalf("operation plan leaked raw controls: out %q err %q", out.String(), errBuf.String())
	}
	for _, want := range []string{
		"installed " + escaped,
		"recovery: recovered " + escaped,
		"version_dir: " + escaped,
		"symlink_target: " + escaped,
		"drop-in (write): " + escaped,
		"config (keep): " + escaped,
		"trash_dir: " + escaped,
		"warning: warn " + escaped,
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("operation plan output missing %q:\n%q", want, out.String())
		}
	}

	// Reload outcome diagnostics (errors and warnings), reason, and error.
	out.Reset()
	errBuf.Reset()
	c.printOperation(&pluginmgr.OperationResult{
		Action: "update", Engine: "alpha",
		Reload: &pluginmgr.ReloadOutcome{
			Attempted: true, Reason: "reloaded " + evil,
			Result: &ctlrt.ReloadResult{Record: &vgruntime.ReloadRecord{
				Errors:   []vgruntime.Diagnostic{{Message: "reload error " + evil}},
				Warnings: []vgruntime.Diagnostic{{Message: "reload warning " + evil}},
			}},
		},
	})
	if hasRawTerminalControl(out.String(), true) || hasRawTerminalControl(errBuf.String(), true) {
		t.Fatalf("reload diagnostics leaked raw controls: out %q err %q", out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "reload: reloaded "+escaped) ||
		!strings.Contains(errBuf.String(), "error: reload rejected: reload error "+escaped) ||
		!strings.Contains(errBuf.String(), "warning: reload: reload warning "+escaped) {
		t.Fatalf("reload diagnostics output: out %q err %q", out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	c.printOperation(&pluginmgr.OperationResult{
		Action: "update", Engine: "alpha",
		Reload: &pluginmgr.ReloadOutcome{Attempted: true, Error: "reload failed " + evil},
	})
	if !strings.Contains(errBuf.String(), "error: reload: reload failed "+escaped) || hasRawTerminalControl(errBuf.String(), true) {
		t.Fatalf("reload error output = %q", errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	c.printOperation(&pluginmgr.OperationResult{
		Action: "update", Engine: "alpha",
		Reload: &pluginmgr.ReloadOutcome{Skipped: true, Reason: "skipped " + evil},
	})
	if !strings.Contains(out.String(), "reload skipped: skipped "+escaped) || hasRawTerminalControl(out.String(), true) {
		t.Fatalf("reload skipped output = %q", out.String())
	}

	// Catalog notices and full info view, including warnings and broken reasons.
	out.Reset()
	errBuf.Reset()
	c.printCatalogNotices(&pluginmgr.CatalogStatus{Warnings: []string{"catalog notice " + evil}})
	c.printInfo(&pluginmgr.InfoResult{
		Engine: "alpha", DisplayName: evil, Description: evil, Publisher: evil,
		Tags: []string{evil}, Status: "active", KeyID: evil,
		Config:   &pluginmgr.InfoConfig{Governing: evil, DropInPath: evil, ConfigPath: evil},
		Manifest: &pluginmgr.InfoManifest{PluginVersion: evil, ConfigTemplate: evil},
		Voices: &pluginmgr.ManifestVoices{Items: []pluginmgr.ManifestVoice{
			{Name: evil, Language: evil, Requires: []string{evil}},
		}},
		Requirements: &pluginmgr.RequirementReport{Requirements: []pluginmgr.RequirementStatus{
			{ID: evil, Kind: evil, Detail: evil, PackageHint: evil},
		}},
		Licenses:      []pluginmgr.LicenseInfo{{Path: evil}},
		Catalog:       &pluginmgr.InfoCatalog{Key: evil, LatestCompatible: evil},
		Warnings:      []string{"info " + evil},
		Broken:        true,
		BrokenReasons: []string{"broken " + evil},
	})
	if hasRawTerminalControl(out.String(), true) {
		t.Fatalf("info view leaked raw controls: %q", out.String())
	}
	for _, want := range []string{
		"warning: catalog notice " + escaped,
		"Engine: alpha",
		"Name: " + escaped,
		"Description: " + escaped,
		"Publisher: " + escaped,
		"Tags: " + escaped,
		"Governing config: " + escaped,
		"Drop-in: " + escaped,
		"Config: " + escaped,
		"version=" + escaped,
		"Config template: " + escaped,
		"Declared voices: " + escaped + " [" + escaped + "] (requires " + escaped + ")",
		"  " + escaped + " (" + escaped + "): missing: " + escaped + " [package hint: " + escaped + "]",
		"License file: " + escaped,
		"Catalog: " + escaped + " latest compatible " + escaped,
		"warning: info " + escaped,
		"broken: broken " + escaped,
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("info view output missing %q:\n%q", want, out.String())
		}
	}

	// Confirmation prompts include user-supplied names and are sanitized too.
	out.Reset()
	errBuf.Reset()
	c.opts.StdinTTY = true
	c.opts.StdoutTTY = true
	c.opts.In = strings.NewReader("n\n")
	if c.confirm("Proceed "+evil, false) {
		t.Fatal("confirm accepted n")
	}
	if hasRawTerminalControl(out.String(), true) ||
		!strings.Contains(out.String(), "Proceed "+escaped+" [y/N] ") {
		t.Fatalf("confirm prompt output = %q", out.String())
	}
}

func TestPluginCLIInstalledStateParity(t *testing.T) {
	e := newPluginTestEnv(t)
	engines := []string{"managed", "flat", "versioned", "alpha", "broken"}
	bundles := map[string]string{}
	cat := &pluginmgr.Catalog{
		SchemaVersion:          pluginmgr.CatalogSchemaVersion,
		AssetContractVersion:   pluginmgr.CatalogAssetContractVersion,
		RequiresManifestSchema: pluginmgr.CatalogRequiresManifest,
		GeneratedAt:            "2026-12-22T10:00:00Z",
		Plugins:                map[string]pluginmgr.CatalogPlugin{},
	}
	for _, name := range engines {
		bp, _ := e.bundle(pluginBundleSpec{Engine: name, Version: "1.0.0", Sign: true})
		bundles[name] = bp
		one := buildPluginCatalog(t, name, e.pubB64, map[string]string{"1.0.0": bp})
		cat.Plugins[name] = one.Plugins[name]
	}
	index := e.catalog(cat, true)

	code, out, errOut := e.run("install", "--file", bundles["managed"], "--trust-key", e.trustKeyPath, "--no-check", "--no-reload", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("install managed = code %d out %q err %q", code, out, errOut)
	}

	pluginsRoot := e.paths.PluginDataDir()
	if err := os.MkdirAll(pluginsRoot, 0o755); err != nil {
		t.Fatalf("mkdir plugins root: %v", err)
	}
	writeTestFixture(t, filepath.Join(pluginsRoot, "voicego-engine-flat"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	const versionedVer = "1.4.2"
	versionedDir := filepath.Join(pluginsRoot, "versioned", versionedVer)
	versionedBinData := []byte("#!/bin/sh\nexit 0\n")
	versionedLicData := []byte("test license\n")
	writeTestFixture(t, filepath.Join(versionedDir, "voicego-engine-versioned"), versionedBinData, 0o755)
	writeTestFixture(t, filepath.Join(versionedDir, "versioned-LICENSE.txt"), versionedLicData, 0o644)
	versionedManifest := &pluginmgr.Manifest{
		SchemaVersion: pluginmgr.ManifestSchemaVersionV1,
		Engine:        "versioned",
		PluginVersion: versionedVer,
		DisplayName:   "Versioned",
		Publisher:     "Test",
		Source:        &pluginmgr.ManifestSource{URL: "https://example.test/plugins/versioned"},
		Compatibility: &pluginmgr.ManifestCompatibility{
			EngineProtocol: &pluginmgr.EngineProtocolRange{Major: pluginmgr.ManifestHostMajor, MinMinor: 0},
			MinVoicego:     "2.7.0",
		},
		Voices: &pluginmgr.ManifestVoices{
			Mode:  "enumerated",
			Items: []pluginmgr.ManifestVoice{{Name: "en", Language: "en"}},
		},
		Files: map[string]pluginmgr.ManifestFile{
			"voicego-engine-versioned": {
				SHA256: sha256HexBytes(versionedBinData), Size: int64(len(versionedBinData)), Mode: "0755",
			},
			"versioned-LICENSE.txt": {
				SHA256: sha256HexBytes(versionedLicData), Size: int64(len(versionedLicData)), Mode: "0644",
			},
		},
	}
	versionedManifestBytes, err := json.Marshal(versionedManifest)
	if err != nil {
		t.Fatalf("marshal versioned manifest: %v", err)
	}
	writeTestFixture(t, filepath.Join(versionedDir, "plugin.json"), versionedManifestBytes, 0o644)
	if err := os.Symlink(filepath.Join("versioned", versionedVer, "voicego-engine-versioned"), filepath.Join(pluginsRoot, "voicego-engine-versioned")); err != nil {
		t.Fatalf("versioned symlink: %v", err)
	}
	writeTestFixture(t, e.ledgerPath("broken"), []byte("{bad"), 0o600)

	type wantState struct {
		installed bool
		managed   bool
		status    string
		version   string
		search    string
	}
	want := map[string]wantState{
		"managed":   {true, true, "active", "1.0.0", "\tinstalled 1.0.0"},
		"flat":      {true, false, "unmanaged", "", "\tinstalled (unmanaged)"},
		"versioned": {true, false, "unmanaged", versionedVer, "\tinstalled " + versionedVer + " (unmanaged)"},
		"alpha":     {false, false, "root-config", "", "\troot-config"},
		"broken":    {true, true, "broken", "", "\tinstalled (broken)"},
	}

	textLines := func(out string) map[string]string {
		t.Helper()
		lines := map[string]string{}
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if line == "" {
				continue
			}
			engine, _, _ := strings.Cut(line, "\t")
			lines[engine] = line
		}
		return lines
	}

	// Search text + JSON.
	code, out, errOut = e.run("search", "--index", index, "--trust-key", e.trustKeyPath, "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("search json = code %d out %q err %q", code, out, errOut)
	}
	var sr pluginmgr.SearchResult
	if err := json.Unmarshal([]byte(out), &sr); err != nil {
		t.Fatalf("search JSON: %v\n%s", err, out)
	}
	searchBy := map[string]pluginmgr.SearchEntry{}
	for _, se := range sr.Plugins {
		searchBy[se.Engine] = se
	}
	var rawSearch struct {
		Plugins []map[string]json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal([]byte(out), &rawSearch); err != nil {
		t.Fatalf("raw search JSON: %v", err)
	}
	rawBy := map[string]map[string]json.RawMessage{}
	for _, p := range rawSearch.Plugins {
		var engine string
		if err := json.Unmarshal(p["engine"], &engine); err != nil {
			t.Fatalf("raw search engine: %v", err)
		}
		rawBy[engine] = p
	}
	for name, w := range want {
		se := searchBy[name]
		if se.Installed != w.installed || se.Managed != w.managed || se.Status != w.status || se.InstalledVersion != w.version {
			t.Fatalf("search JSON %s = %+v, want %+v", name, se, w)
		}
		if _, ok := rawBy[name]["managed"]; !ok {
			t.Fatalf("search JSON %s missing managed", name)
		}
		if _, ok := rawBy[name]["status"]; !ok {
			t.Fatalf("search JSON %s missing status", name)
		}
		if w.version != "" {
			var got string
			if err := json.Unmarshal(rawBy[name]["installed_version"], &got); err != nil || got != w.version {
				t.Fatalf("search JSON %s installed_version = %q err=%v", name, got, err)
			}
		}
	}
	code, out, errOut = e.run("search", "--index", index, "--trust-key", e.trustKeyPath)
	if code != 0 || errOut != "" {
		t.Fatalf("search text = code %d out %q err %q", code, out, errOut)
	}
	for name, w := range want {
		line := textLines(out)[name]
		if !strings.HasSuffix(line, w.search) {
			t.Fatalf("search text %s = %q, want suffix %q", name, line, w.search)
		}
	}

	// List text + JSON.
	code, out, errOut = e.run("list", "--installed", "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("list json = code %d out %q err %q", code, out, errOut)
	}
	var lr pluginmgr.ListResult
	if err := json.Unmarshal([]byte(out), &lr); err != nil {
		t.Fatalf("list JSON: %v\n%s", err, out)
	}
	listBy := map[string]pluginmgr.PluginSummary{}
	for _, pl := range lr.Plugins {
		listBy[pl.Engine] = pl
	}
	for name, w := range want {
		pl := listBy[name]
		ver := pl.ActiveVersion
		if ver == "" {
			ver = pl.Version
		}
		if pl.Installed != w.installed || pl.Managed != w.managed || pl.Status != w.status || ver != w.version {
			t.Fatalf("list JSON %s = %+v, want %+v", name, pl, w)
		}
	}
	code, out, errOut = e.run("list", "--installed")
	if code != 0 || errOut != "" {
		t.Fatalf("list text = code %d out %q err %q", code, out, errOut)
	}
	for name, w := range want {
		line := textLines(out)[name]
		if !strings.HasSuffix(line, w.search) {
			t.Fatalf("list text %s = %q, want suffix %q", name, line, w.search)
		}
	}

	// Info text + JSON.
	for name, w := range want {
		code, out, errOut = e.run("info", name, "--index", index, "--trust-key", e.trustKeyPath, "--json")
		if code != 0 || errOut != "" {
			t.Fatalf("info %s json = code %d out %q err %q", name, code, out, errOut)
		}
		var ir pluginmgr.InfoResult
		if err := json.Unmarshal([]byte(out), &ir); err != nil {
			t.Fatalf("info %s JSON: %v\n%s", name, err, out)
		}
		ver := ir.ActiveVersion
		if ver == "" {
			ver = ir.Version
		}
		if ir.Installed != w.installed || ir.Managed != w.managed || ir.Status != w.status || ver != w.version {
			t.Fatalf("info JSON %s = %+v, want %+v", name, ir, w)
		}
		code, out, errOut = e.run("info", name, "--index", index, "--trust-key", e.trustKeyPath)
		if code != 0 || errOut != "" {
			t.Fatalf("info %s text = code %d out %q err %q", name, code, out, errOut)
		}
		if !strings.Contains(out, "Status: "+w.status+"\n") {
			t.Fatalf("info %s text missing status %q:\n%s", name, w.status, out)
		}
		wantInstalled := "Installed: no\n"
		if w.installed {
			wantInstalled = "Installed: yes\n"
		}
		if !strings.Contains(out, wantInstalled) {
			t.Fatalf("info %s text missing %q:\n%s", name, wantInstalled, out)
		}
		if w.managed != strings.Contains(out, "Managed: yes\n") {
			t.Fatalf("info %s text managed mismatch:\n%s", name, out)
		}
		if w.version != "" && !strings.Contains(out, "Version: "+w.version+"\n") {
			t.Fatalf("info %s text missing version %q:\n%s", name, w.version, out)
		}
	}
}
