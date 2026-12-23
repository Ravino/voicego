package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voicego/internal/ctl"
	"voicego/internal/pluginmgr"
)

type cliModelFixture struct {
	e         *pluginTestEnv
	index     string
	idxArgs   []string
	modelsDir string
	assets    []pluginmgr.CatalogModelAsset
}

func writeCLIModelArchive(t *testing.T, dir, id, content string) pluginmgr.CatalogModelAsset {
	t.Helper()
	type entry struct {
		name string
		dir  bool
		body []byte
	}
	entries := []entry{
		{name: id, dir: true},
		{name: id + "/model.onnx", body: []byte(content)},
		{name: id + "/tokens.txt", body: []byte("tokens")},
		{name: id + "/espeak-ng-data", dir: true},
		{name: id + "/espeak-ng-data/phontab", body: []byte("espeak")},
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, en := range entries {
		hdr := &tar.Header{Name: en.name, ModTime: time.Unix(1700000000, 0).UTC()}
		if en.dir {
			hdr.Typeflag = tar.TypeDir
			hdr.Mode = 0o755
		} else {
			hdr.Typeflag = tar.TypeReg
			hdr.Mode = 0o644
			hdr.Size = int64(len(en.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if !en.dir {
			if _, err := tw.Write(en.body); err != nil {
				t.Fatalf("tar body: %v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	archive := buf.Bytes()
	path := filepath.Join(dir, id+".tar.gz")
	writeTestFixture(t, path, archive, 0o644)
	return pluginmgr.CatalogModelAsset{
		ID:          id,
		DisplayName: "Voice " + strings.ToUpper(strings.TrimPrefix(id, "voice-")),
		Language:    "en",
		Voice:       id,
		License:     "MIT",
		LicenseURL:  "https://example.test/license/" + id,
		Recommended: id == "voice-a",
		InstallPath: id,
		Assets: []pluginmgr.CatalogAsset{{
			Variant: "bundled",
			OS:      "linux",
			Arch:    "amd64",
			URL:     "file://" + path,
			SHA256:  sha256HexBytes(archive),
			Size:    int64(len(archive)),
			Format:  pluginmgr.ModelAssetFormatTarGz,
		}},
	}
}

func newCLIModelFixture(t *testing.T, sign bool) *cliModelFixture {
	t.Helper()
	e := newPluginTestEnv(t)
	modelsDir := filepath.Join(e.parent, "models")
	bundle, _ := e.bundle(pluginBundleSpec{
		Engine:   "piper",
		Version:  "1.0.0",
		Sign:     true,
		Template: "models_path = \"\"\nvoice = \"en\"\n",
		Runtime: &pluginmgr.ManifestRuntime{Requirements: []pluginmgr.Requirement{{
			ID: "piper_models", Kind: "model_dir", ConfigKey: "models_path",
			ProvidedBy: []string{"user"}, Default: modelsDir,
		}}},
	})
	cat := buildPluginCatalog(t, "piper", e.pubB64, map[string]string{"1.0.0": bundle})
	models := []pluginmgr.CatalogModelAsset{
		writeCLIModelArchive(t, e.parent, "voice-a", "onnx-a"),
		writeCLIModelArchive(t, e.parent, "voice-b", "onnx-b"),
	}
	p := cat.Plugins["piper"]
	v := p.Versions["1.0.0"]
	v.ModelAssets = models
	v.ModelRequirements = []byte(fmt.Sprintf(`{"kind":"model_dir","config_key":"models_path","default":%q}`, modelsDir))
	p.Versions["1.0.0"] = v
	cat.Plugins["piper"] = p
	index := e.catalog(cat, sign)
	return &cliModelFixture{
		e: e, index: index, idxArgs: []string{"--index", index, "--trust-key", e.trustKeyPath},
		modelsDir: modelsDir, assets: models,
	}
}

func (f *cliModelFixture) args(extra ...string) []string {
	return append(append([]string{}, extra...), f.idxArgs...)
}

func (f *cliModelFixture) ttyOpts(input string) ctl.Options {
	opts := f.e.baseOptions()
	opts.StdinTTY = true
	opts.StdoutTTY = true
	opts.In = strings.NewReader(input)
	return opts
}

func TestPluginCLIPiperModelsTTYAndInfo(t *testing.T) {
	f := newCLIModelFixture(t, true)
	base := []string{"install", "piper", "--no-check", "--no-reload"}

	// Non-interactive without --yes/explicit selection is refused (exit 2).
	code, out, errOut := f.e.run(f.args(append(base, "--json")...)...)
	if code != 2 || !strings.Contains(errOut, "--yes") || !strings.Contains(errOut, "--model") {
		t.Fatalf("noninteractive no consent = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Lstat(f.e.symlink("piper")); err == nil {
		t.Fatal("piper installed without consent")
	}

	// TTY shows the plan (id, display name, size, license, destination,
	// recommended marker) and declining makes no state changes.
	code, out, errOut = f.e.runOpts(f.ttyOpts("n\n"), f.args(base...)...)
	if code != 1 || errOut != "" {
		t.Fatalf("tty decline = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{"Models path:", "voice-a", "Voice A", "recommended", "selected", "MIT", "https://example.test/license/voice-a", "destination:", "Download and install the selected models"} {
		if !strings.Contains(out, want) {
			t.Fatalf("tty plan missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "aborted") {
		t.Fatalf("tty decline output = %q", out)
	}
	if _, err := os.Lstat(f.e.symlink("piper")); err == nil {
		t.Fatal("declined model flow installed piper")
	}
	if _, err := os.Stat(f.modelsDir); err == nil {
		t.Fatal("declined model flow created models dir")
	}

	// TTY accepting downloads the recommended model and installs piper.
	code, out, errOut = f.e.runOpts(f.ttyOpts("y\n"), f.args(base...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("tty accept = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{"Voice A", "recommended", "destination:", "downloaded"} {
		if !strings.Contains(out, want) {
			t.Fatalf("tty install output missing %q:\n%s", want, out)
		}
	}
	if _, err := os.Lstat(f.e.symlink("piper")); err != nil {
		t.Fatalf("piper symlink missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.modelsDir, "voice-a", "model.onnx")); err != nil {
		t.Fatalf("model target missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.modelsDir, "voice-b")); err == nil {
		t.Fatal("non-recommended model installed")
	}

	// info text shows model entries with state, size, license and link.
	code, out, errOut = f.e.run("info", "piper", "--index", f.index, "--trust-key", f.e.trustKeyPath)
	if code != 0 || errOut != "" {
		t.Fatalf("info piper = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{"Models path: " + f.modelsDir, "Models:", "voice-a", "Voice A", "recommended", "installed", "managed", "MIT", "https://example.test/license/voice-a", "destination: " + filepath.Join(f.modelsDir, "voice-a"), "voice-b", "Voice B", "available", "https://example.test/license/voice-b"} {
		if !strings.Contains(out, want) {
			t.Fatalf("info output missing %q:\n%s", want, out)
		}
	}

	// info JSON exposes model entries and models_path.
	code, out, errOut = f.e.run("info", "piper", "--index", f.index, "--trust-key", f.e.trustKeyPath, "--json")
	if code != 0 || errOut != "" {
		t.Fatalf("info json = code %d out %q err %q", code, out, errOut)
	}
	var parsed struct {
		ModelsPath string                `json:"models_path"`
		Models     []pluginmgr.InfoModel `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("info json parse: %v\n%s", err, out)
	}
	if parsed.ModelsPath != f.modelsDir || len(parsed.Models) != 2 {
		t.Fatalf("info json = %+v", parsed)
	}
	if parsed.Models[0].ID != "voice-a" || !parsed.Models[0].Installed || !parsed.Models[0].Managed || parsed.Models[0].Status != "installed" || !parsed.Models[0].Recommended || parsed.Models[0].License != "MIT" || parsed.Models[0].LicenseURL == "" || parsed.Models[0].Size <= 0 {
		t.Fatalf("info json installed = %+v", parsed.Models[0])
	}
	if parsed.Models[1].ID != "voice-b" || parsed.Models[1].Installed || parsed.Models[1].Status != "available" {
		t.Fatalf("info json available = %+v", parsed.Models[1])
	}
}

func TestPluginCLIPiperModelsFlagsDryRunTrustOffline(t *testing.T) {
	f := newCLIModelFixture(t, true)
	base := []string{"install", "piper", "--no-check", "--no-reload"}

	// Dry-run non-interactive prints the plan without downloads or writes.
	code, out, errOut := f.e.run(f.args(append(base, "--dry-run")...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("dry-run = code %d out %q err %q", code, out, errOut)
	}
	for _, want := range []string{"Models path:", "voice-a", "Voice A", "recommended", "selected", "MIT", "license:", "destination:", "Selected models: voice-a"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry-run output missing %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(f.modelsDir); err == nil {
		t.Fatal("dry-run created models dir")
	}
	if _, err := os.Lstat(f.e.symlink("piper")); err == nil {
		t.Fatal("dry-run installed piper")
	}
	if entries, _ := os.ReadDir(f.e.paths.DownloadsDir()); len(entries) > 0 {
		t.Fatalf("dry-run downloaded cache files: %v", entries)
	}

	// Dry-run JSON includes the model plan.
	code, out, errOut = f.e.run(f.args(append(base, "--dry-run", "--json")...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("dry-run json = code %d out %q err %q", code, out, errOut)
	}
	var dry struct {
		DryRun bool `json:"dry_run"`
		Plan   *struct {
			Models *pluginmgr.InstallModelPlan `json:"models"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(out), &dry); err != nil {
		t.Fatalf("dry-run json parse: %v\n%s", err, out)
	}
	if !dry.DryRun || dry.Plan == nil || dry.Plan.Models == nil || len(dry.Plan.Models.SelectedIDs) != 1 || dry.Plan.Models.SelectedIDs[0] != "voice-a" || dry.Plan.Models.TotalBytes != f.assets[0].Assets[0].Size {
		t.Fatalf("dry-run json = %+v out %s", dry, out)
	}

	// Explicit --model selects the non-recommended model non-interactively.
	code, out, errOut = f.e.run(f.args(append(base, "--model", "voice-b")...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("explicit model = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(f.modelsDir, "voice-b", "model.onnx")); err != nil {
		t.Fatalf("explicit model target missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.modelsDir, "voice-a")); err == nil {
		t.Fatal("explicit --model installed recommended model too")
	}

	// Repeated --model flags download both selected models.
	repeat := newCLIModelFixture(t, true)
	code, out, errOut = repeat.e.run(repeat.args(append(base, "--model", "voice-a", "--model", "voice-b", "--yes")...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("repeated --model = code %d out %q err %q", code, out, errOut)
	}
	for _, id := range []string{"voice-a", "voice-b"} {
		if _, err := os.Stat(filepath.Join(repeat.modelsDir, id, "model.onnx")); err != nil {
			t.Fatalf("repeated --model missing %s: %v", id, err)
		}
	}

	// Offline install succeeds from the cached catalog/bundle/model archive.
	f2 := newCLIModelFixture(t, true)
	// Prime caches with a failed dry-run? Dry-run does not download; instead
	// prime the catalog and engine/model caches via a real install that fails
	// at preflight is hard from CLI, so verify offline miss first.
	code, _, errOut = f2.e.run(f2.args(append(base, "--yes", "--offline")...)...)
	if code != 1 {
		t.Fatalf("offline miss = code %d err %q", code, errOut)
	}
	if _, err := os.Lstat(f2.e.symlink("piper")); err == nil {
		t.Fatal("offline miss installed piper")
	}
	if _, err := os.Stat(f2.modelsDir); err == nil {
		t.Fatal("offline miss created models dir")
	}

	// Repeat the model step on a cache-primed fixture using test key.
	f3 := newCLIModelFixture(t, true)
	// Install once, remove, then install offline with --yes.
	code, out, errOut = f3.e.run(f3.args(append(base, "--yes")...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("prime install = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = f3.e.run("remove", "piper", "--no-reload")
	if code != 0 {
		t.Fatalf("remove = code %d out %q err %q", code, out, errOut)
	}
	code, out, errOut = f3.e.run(f3.args(append(base, "--yes", "--offline")...)...)
	if code != 0 || errOut != "" {
		t.Fatalf("offline cached install = code %d out %q err %q", code, out, errOut)
	}
	if !strings.Contains(out, "already installed") {
		t.Fatalf("offline cached model output = %q", out)
	}

	// Signed catalog with test key, but model flow through --allow-unsigned
	// on an unsigned catalog is refused (exit 2) with a clear message.
	unsigned := newCLIModelFixture(t, false)
	code, out, errOut = unsigned.e.run(unsigned.args(append(base, "--allow-unsigned", "--yes")...)...)
	if code != 2 || !strings.Contains(errOut, "refusing to download models from an unsigned catalog") {
		t.Fatalf("unsigned model install = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Lstat(unsigned.e.symlink("piper")); err == nil {
		t.Fatal("unsigned model install installed piper")
	}
	if _, err := os.Stat(unsigned.modelsDir); err == nil {
		t.Fatal("unsigned model install created models dir")
	}

	// --no-models with no usable models_path fails preflight (exit 4).
	nomodels := newCLIModelFixture(t, true)
	code, out, errOut = nomodels.e.run(nomodels.args(append(base, "--no-models", "--yes")...)...)
	if code != 4 {
		t.Fatalf("no-models preflight = code %d out %q err %q", code, out, errOut)
	}
	if _, err := os.Lstat(nomodels.e.symlink("piper")); err == nil {
		t.Fatal("no-models preflight failure installed piper")
	}
	if _, err := os.Stat(nomodels.modelsDir); err == nil {
		t.Fatal("no-models created models dir")
	}

	// Conflicting flags are usage errors (exit 2).
	for _, extra := range [][]string{
		{"--model", "voice-a", "--no-models"},
		{"--model", "voice-a", "--all-models"},
		{"--model", "unknown"},
	} {
		code, _, errOut = nomodels.e.run(nomodels.args(append(append(base, "--yes"), extra...)...)...)
		if code != 2 {
			t.Fatalf("flags %v = code %d err %q", extra, code, errOut)
		}
	}
}
