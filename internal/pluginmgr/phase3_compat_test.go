package pluginmgr

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
	enginehost "voicego/internal/plugin"
)

// TestSelectAssetForHostPermutationInvariantAndDefaults guards the
// deterministic ordering contract: shuffling catalog assets must not change the
// chosen variant or the reported rejection order, and an empty host OS/arch
// defaults to the runtime platform.
func TestSelectAssetForHostPermutationInvariantAndDefaults(t *testing.T) {
	host := hostcompat.HostProfile{
		OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36",
		GLIBCXXMax: "3.4.30", Kernel: "6.6.12",
	}
	oldReq := mustHostReq(t, `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`)
	tooNewReq := mustHostReq(t, `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.40"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`)
	armReq := mustHostReq(t, `{"os":"linux","arch":"arm64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`)
	assets := []CatalogAsset{
		hostSelectionAsset("native-old", "linux", "amd64", "https://example.test/native.tar.gz", oldReq),
		hostSelectionAsset("bundled-old", "linux", "amd64", "https://example.test/bundled.tar.gz", oldReq),
		hostSelectionAsset("native-too-new", "linux", "amd64", "https://example.test/too-new.tar.gz", tooNewReq),
		hostSelectionAsset("arm-only", "linux", "arm64", "https://example.test/arm.tar.gz", armReq),
	}

	permutations := [][]int{
		{0, 1, 2, 3}, {3, 2, 1, 0}, {1, 0, 3, 2},
		{2, 3, 0, 1}, {1, 3, 0, 2}, {2, 0, 3, 1},
	}
	var wantChosen string
	var wantRejected string
	for i, perm := range permutations {
		ordered := make([]CatalogAsset, 0, len(assets))
		for _, idx := range perm {
			ordered = append(ordered, assets[idx])
		}
		chosen, sel, warns, err := SelectAssetForHost(&CatalogVersion{PluginVersion: "1.0.0", Assets: ordered}, host, "")
		if err != nil {
			t.Fatalf("permutation %d: %v", i, err)
		}
		if len(warns) != 0 {
			t.Fatalf("permutation %d warnings = %v", i, warns)
		}
		if chosen.Variant != "bundled-old" {
			t.Fatalf("permutation %d chosen = %s, want bundled-old", i, chosen.Variant)
		}
		if sel == nil || sel.Chosen == nil || sel.ChosenID != "bundled-old" {
			t.Fatalf("permutation %d selection = %+v", i, sel)
		}
		var rparts []string
		for _, r := range sel.Rejected {
			rparts = append(rparts, r.Variant+"|"+strings.Join(r.Unmet, ";"))
		}
		gotRejected := strings.Join(rparts, ",")
		if i == 0 {
			wantChosen = chosen.Variant
			wantRejected = gotRejected
			if !sel.Rejected[0].Selected || sel.Rejected[0].Variant != "bundled-old" {
				t.Fatalf("first rejection not selected entry: %+v", sel.Rejected)
			}
		} else if gotRejected != wantRejected || chosen.Variant != wantChosen {
			t.Fatalf("permutation %d not deterministic:\n got %s / %s\nwant %s / %s", i, chosen.Variant, gotRejected, wantChosen, wantRejected)
		}
	}

	// Empty host OS/arch fields default to the runtime platform rather than
	// failing selection on an all-mismatch. Only meaningful on platforms the
	// schema supports.
	if runtime.GOOS == "linux" && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") {
		rtAsset := hostSelectionAsset("bundled", "linux", runtime.GOARCH, "https://example.test/rt.tar.gz", oldReq)
		if runtime.GOARCH == "arm64" {
			rtAsset.HostRequirements = armReq
		}
		chosen, _, _, err := SelectAssetForHost(&CatalogVersion{PluginVersion: "2.0.0", Assets: []CatalogAsset{rtAsset}},
			hostcompat.HostProfile{LibcType: "glibc", LibcVersion: "2.36", GLIBCXXMax: "3.4.30", Kernel: "6.6.12"}, "")
		if err != nil || chosen == nil || chosen.Variant != "bundled" {
			t.Fatalf("default host selection = %+v, %v", chosen, err)
		}
	}

	// Variant override chooses exactly the requested variant when compatible,
	// and fails closed with override diagnostics when it is not.
	overrideAssets := []CatalogAsset{
		hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/b.tar.gz", oldReq),
		hostSelectionAsset("native", "linux", "amd64", "https://example.test/n.tar.gz", oldReq),
	}
	chosen, sel, _, err := SelectAssetForHost(&CatalogVersion{PluginVersion: "1.0.0", Assets: overrideAssets}, host, "native")
	if err != nil || chosen == nil || chosen.Variant != "native" {
		t.Fatalf("variant override chosen = %+v, %v", chosen, err)
	}
	if sel == nil || len(sel.Rejected) != 1 || sel.Rejected[0].Variant != "native" || !sel.Rejected[0].Selected {
		t.Fatalf("variant override selection = %+v", sel)
	}
	chosen, sel, _, err = SelectAssetForHost(&CatalogVersion{PluginVersion: "1.0.0", Assets: overrideAssets}, host, "missing")
	if err == nil || chosen != nil || strings.Contains(err.Error(), "no missing asset") == false {
		t.Fatalf("unknown override = chosen %+v sel %+v err %v", chosen, sel, err)
	}
	chosen, sel, _, err = SelectAssetForHost(&CatalogVersion{PluginVersion: "1.0.0", Assets: []CatalogAsset{
		hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/b.tar.gz", oldReq),
		hostSelectionAsset("native-new", "linux", "amd64", "https://example.test/n.tar.gz", tooNewReq),
	}}, host, "native-new")
	var se *hostcompat.SelectionError
	if !errors.As(err, &se) || chosen != nil {
		t.Fatalf("incompatible override = chosen %+v err %v", chosen, err)
	}
	if !errors.Is(err, hostcompat.ErrNoCompatibleArtifact) {
		t.Fatalf("incompatible override error %v does not wrap ErrNoCompatibleArtifact", err)
	}
	// A variant override filters the candidate set to that variant, so the
	// selection reports only the override rejection.
	if sel == nil || len(sel.Rejected) != 1 || sel.Rejected[0].Variant != "native-new" ||
		!strings.Contains(strings.Join(sel.Rejected[0].Unmet, ";"), "libc") {
		t.Fatalf("incompatible override rejections = %+v", sel)
	}

	// Nil version and empty asset lists fail closed instead of panicking.
	if _, _, _, err := SelectAssetForHost(nil, host, ""); err == nil {
		t.Fatal("nil version accepted")
	}
	if _, _, _, err := SelectAssetForHost(&CatalogVersion{PluginVersion: "1.0.0"}, host, ""); err == nil {
		t.Fatal("empty asset list accepted")
	}

	// musl host does not match a glibc-only artifact, and an unknown kernel
	// fails closed when the artifact declares kernel_min.
	muslHost := hostcompat.HostProfile{OS: "linux", Arch: "amd64", LibcType: "musl", LibcVersion: "1.2.4", Kernel: "6.6.12"}
	cvGlibc := &CatalogVersion{PluginVersion: "1.0.0", Assets: []CatalogAsset{
		hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/b.tar.gz", oldReq),
	}}
	if _, sel, _, err := SelectAssetForHost(cvGlibc, muslHost, ""); err == nil || sel == nil || len(sel.Rejected) == 0 ||
		!strings.Contains(strings.Join(sel.Rejected[0].Unmet, ";"), "libc") {
		t.Fatalf("glibc artifact on musl = sel %+v err %v", sel, err)
	}
	noKernel := host
	noKernel.Kernel = ""
	if _, sel, _, err := SelectAssetForHost(cvGlibc, noKernel, ""); err == nil || sel == nil || len(sel.Rejected) == 0 ||
		!strings.Contains(strings.Join(sel.Rejected[0].Unmet, ";"), "kernel") {
		t.Fatalf("kernel_min artifact with unknown kernel = sel %+v err %v", sel, err)
	}
}

func TestHostRequirementsStrictParsingMatrix(t *testing.T) {
	validGlibc := `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":["libstdc++.so.6"]}`
	if _, err := hostcompat.ParseHostRequirements([]byte(validGlibc)); err != nil {
		t.Fatalf("valid native requirement rejected: %v", err)
	}
	if _, err := hostcompat.ParseHostRequirements([]byte(`{"os":"linux","arch":"arm64","libc":{"type":"musl","min_version":"1.2"},"glibcxx_max":null,"bundled_libs":[]}`)); err != nil {
		t.Fatalf("valid musl requirement rejected: %v", err)
	}
	if _, err := hostcompat.ParseHostRequirements([]byte(`{"os":"any","arch":"any"}`)); err != nil {
		t.Fatalf("valid data requirement rejected: %v", err)
	}

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "  ", "is required"},
		{"missing os", `{"arch":"amd64"}`, "os is required"},
		{"missing arch", `{"os":"linux"}`, "arch is required"},
		{"unsupported os", `{"os":"darwin","arch":"amd64"}`, "unsupported"},
		{"unsupported arch", `{"os":"linux","arch":"riscv64"}`, "unsupported"},
		{"mixed any", `{"os":"any","arch":"amd64"}`, "both be any"},
		{"data with bundled libs", `{"os":"any","arch":"any","bundled_libs":[]}`, "may declare only os and arch"},
		{"data with libc", `{"os":"any","arch":"any","libc":{"type":"glibc","min_version":"2.31"}}`, "may declare only os and arch"},
		{"native missing glibcxx_max", `{"os":"linux","arch":"amd64","bundled_libs":[]}`, "glibcxx_max is required"},
		{"native missing bundled_libs", `{"os":"linux","arch":"amd64","glibcxx_max":null}`, "bundled_libs is required"},
		{"native unknown field", `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"extra":1}`, "unknown field"},
		{"native trailing data", `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[]} {"x":1}`, "after top-level value"},
		{"libc unsupported", `{"os":"linux","arch":"amd64","libc":{"type":"uclibc","min_version":"1.0"},"glibcxx_max":null,"bundled_libs":[]}`, "unsupported"},
		{"libc bad version", `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2"},"glibcxx_max":null,"bundled_libs":[]}`, "invalid"},
		{"musl with glibcxx", `{"os":"linux","arch":"amd64","libc":{"type":"musl","min_version":"1.2"},"glibcxx_max":"3.4.25","bundled_libs":[]}`, "must not declare glibcxx_max"},
		{"bad glibcxx", `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.x","bundled_libs":[]}`, "invalid"},
		{"bad kernel", `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"kernel_min":"6.6-rc1"}`, "invalid"},
		{"bundles libc", `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":["libc.so.6"]}`, "must not bundle host glibc"},
		{"bundles ld-linux", `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":["ld-linux-x86-64.so.2"]}`, "must not bundle host glibc"},
		{"bundles ld-musl", `{"os":"linux","arch":"amd64","libc":{"type":"musl","min_version":"1.2"},"glibcxx_max":null,"bundled_libs":["ld-musl-x86_64.so.1"]}`, "must not bundle host glibc"},
		{"duplicate bundled lib", `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":["libfoo.so","libfoo.so"]}`, "duplicate"},
		{"invalid bundled lib", `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":["../libfoo.so"]}`, "invalid library name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := hostcompat.ParseHostRequirements([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if !errors.Is(err, hostcompat.ErrInvalidRequirements) {
				t.Fatalf("error %v does not wrap ErrInvalidRequirements", err)
			}
		})
	}
}

// TestVerifyStagedVersionAssetEdgeCases extends staged recheck coverage to
// missing/dir paths, nil inputs, over-size downloads and case-insensitive
// digest comparison.
func TestVerifyStagedVersionAssetEdgeCases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "staged.tar.gz")
	data := []byte("staged-payload")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write staged: %v", err)
	}
	host := hostcompat.HostProfile{
		OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36",
		GLIBCXXMax: "3.4.30", Kernel: "6.6.12",
	}
	req := mustHostReq(t, `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`)
	base := CatalogAsset{
		Variant: "bundled", OS: "linux", Arch: "amd64", URL: "https://example.test/bundle.tar.gz",
		SHA256: sha256HexBytes(data), Size: int64(len(data)), Format: "tar.gz", HostRequirements: req,
	}

	// Uppercase digest in the catalog still matches the lowercase file hash.
	upper := base
	upper.SHA256 = strings.ToUpper(base.SHA256)
	if err := verifyStagedVersionAsset(host, &upper, path); err != nil {
		t.Fatalf("uppercase digest rejected: %v", err)
	}

	if err := verifyStagedVersionAsset(host, nil, path); err == nil {
		t.Fatal("nil asset accepted")
	} else {
		assertExitCode(t, err, configedit.ExitValidation)
	}

	missingPath := filepath.Join(dir, "absent.tar.gz")
	if err := verifyStagedVersionAsset(host, &base, missingPath); err == nil {
		t.Fatal("missing staged path accepted")
	} else {
		assertExitCode(t, err, configedit.ExitOperational)
	}

	if err := verifyStagedVersionAsset(host, &base, dir); err == nil {
		t.Fatal("directory staged path accepted")
	} else {
		assertExitCode(t, err, configedit.ExitValidation)
	}

	// Extra bytes on disk fail the size check even when the prefix matches.
	over := base
	over.Size = int64(len(data)) - 1
	if err := verifyStagedVersionAsset(host, &over, path); err == nil || !strings.Contains(err.Error(), "size") {
		t.Fatalf("size mismatch error = %v", err)
	}

	// A zero catalog size skips only the size check; the digest is still
	// enforced.
	noSize := base
	noSize.Size = 0
	if err := verifyStagedVersionAsset(host, &noSize, path); err != nil {
		t.Fatalf("zero catalog size rejected matching digest: %v", err)
	}
	noSize.SHA256 = strings.Repeat("0", 64)
	if err := verifyStagedVersionAsset(host, &noSize, path); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("zero catalog size with bad digest error = %v", err)
	}
}

// TestInstallOptionErrorsAndVariantOverride exercises option resolution
// failure modes and variant selection override on the generic fixture.
func TestInstallOptionErrorsAndVariantOverride(t *testing.T) {
	_, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
	ctx := t.Context()
	cases := []struct {
		name string
		opts map[string]string
		want string
	}{
		{"unknown option", map[string]string{"bogus": "x"}, "unknown install option"},
		{"bad enum", map[string]string{"model_tag": "medium"}, "model_tag"},
		{"bad bool", map[string]string{"enable": "yes"}, "true or false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := InstallAssets(ctx, mgr, AssetInstallRequest{
				Engine: "custom", Assets: []string{"voice-small"}, InstallOptions: tc.opts, DryRun: true,
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			assertExitCode(t, err, configedit.ExitValidation)
		})
	}

	// Variant option is only recognized when the kind declares one; generic
	// fixture does not, so --install-option variant=fake must be rejected.
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"}, InstallOptions: map[string]string{"variant": "data"}, DryRun: true,
	}); err == nil || !strings.Contains(err.Error(), "unknown install option") {
		t.Fatalf("undeclared variant option error = %v", err)
	}

	// A required option with no default must fail the install cleanly (no
	// tree/config/ledger writes).
	reqWorld := newRequiredOptionWorld(t)
	if _, err := reqWorld.mgr.Install(t.Context(), InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
		t.Fatalf("install engine: %v", err)
	}
	_, err := InstallAssets(t.Context(), reqWorld.mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}})
	if err == nil || !strings.Contains(err.Error(), "is required") {
		t.Fatalf("required option install error = %v", err)
	}
	assertExitCode(t, err, configedit.ExitValidation)
	if pathExists(filepath.Join(reqWorld.e.paths.EngineDataDir("custom"), "voice-small")) {
		t.Fatal("required option failure created asset tree")
	}
}

type requiredOptionWorld struct {
	e   *testEnv
	mgr *Manager
}

func newRequiredOptionWorld(t *testing.T) *requiredOptionWorld {
	t.Helper()
	e := newTestEnv(t)
	manifest := genericAssetsManifest()
	kind := manifest.Kinds["voices"]
	kind.InstallOptions.Required = []string{"model_tag"}
	prop := kind.InstallOptions.Properties["model_tag"]
	prop.Default = nil
	kind.InstallOptions.Properties["model_tag"] = prop
	manifest.Kinds["voices"] = kind
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: manifest, Runtime: genericRuntime(),
	})
	dir := filepath.Join(e.parent, "assets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	index, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1", mutate: func(d *CatalogAssetDescriptor) { d.Recommended = true }}})
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	return &requiredOptionWorld{e: e, mgr: mgr}
}

// TestSeedsNestedKeyEmptyValueAndBindingConflict covers key-presence edge
// cases: dotted TOML section keys, empty-string values that a seed replaces,
// and binding-root conflicts that must fail before writes.
func TestSeedsNestedKeyEmptyValueAndBindingConflict(t *testing.T) {
	e := newTestEnv(t)
	manifest := genericAssetsManifest()
	kind := manifest.Kinds["voices"]
	kind.Seeds = append(kind.Seeds,
		ManifestAssetSeed{RuntimeKey: "section.key", ValueFrom: "literal:section-seed"},
		ManifestAssetSeed{RuntimeKey: "nested.key", ValueFrom: "literal:nested-seed"},
	)
	manifest.Kinds["voices"] = kind
	schema := genericSchema()
	schema.Fields = append(schema.Fields,
		enginehost.PluginConfigField{Key: "section.key", Type: "string"},
		enginehost.PluginConfigField{Key: "nested.key", Type: "string"},
	)
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n[section]\nkey = \"\"\n", Schema: schema, Assets: manifest, Runtime: genericRuntime(),
	})
	dir := filepath.Join(e.parent, "assets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	index, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	if _, err := mgr.Install(t.Context(), InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
		t.Fatalf("install engine: %v", err)
	}
	cfgPath := e.paths.EngineConfigPath("custom")
	// Binding conflict: an explicit data_path that points elsewhere must fail
	// validation before staging any asset tree.
	writeTestFile(t, cfgPath, []byte("voice = \"en\"\ndata_path = \"/tmp/elsewhere\"\n"), 0o600)
	before, _ := os.ReadFile(cfgPath)
	_, err := InstallAssets(t.Context(), mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true})
	if err == nil || !strings.Contains(err.Error(), "binding conflict") {
		t.Fatalf("binding conflict error = %v", err)
	}
	assertExitCode(t, err, configedit.ExitValidation)
	after, _ := os.ReadFile(cfgPath)
	if string(after) != string(before) {
		t.Fatalf("binding conflict modified config: %q", after)
	}
	if pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")) {
		t.Fatal("binding conflict created asset tree")
	}

	// section.key exists as a TOML section key with an empty string value and
	// nested.key is absent; both must stay pending and be seeded.
	writeTestFile(t, cfgPath, []byte("voice = \"en\"\ncustom_model = \"existing\"\ncustom_enabled = false\ndata_path = \""+e.paths.EngineDataDir("custom")+"\"\n[section]\nkey = \"\"\n"), 0o600)
	res, err := InstallAssets(t.Context(), mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}})
	requireNoError(t, err, "install with nested key present")
	skipped := map[string]AssetSeedView{}
	for _, s := range append(append([]AssetSeedView{}, res.Assets[0].SeedsSkipped...), res.SeedsSkipped...) {
		skipped[s.RuntimeKey] = s
	}
	for _, key := range []string{"custom_model", "data_path"} {
		if s, ok := skipped[key]; !ok || s.Reason != "key_present" {
			t.Fatalf("seed %s skipped = %+v (all=%+v)", key, s, skipped)
		}
	}
	if s, ok := skipped["custom_enabled"]; !ok || s.Reason != "condition_not_met" {
		t.Fatalf("custom_enabled skipped = %+v (all=%+v)", s, skipped)
	}
	for _, key := range []string{"section.key", "nested.key"} {
		if seed, ok := skipped[key]; ok {
			t.Fatalf("%s unexpectedly skipped: %+v", key, seed)
		}
	}
	pending := map[string]AssetSeedView{}
	for _, s := range append(append([]AssetSeedView{}, res.Assets[0].Seeds...), res.Seeds...) {
		pending[s.RuntimeKey] = s
	}
	for key, want := range map[string]string{"section.key": "section-seed", "nested.key": "nested-seed"} {
		if s, ok := pending[key]; !ok || s.Value != want {
			t.Fatalf("%s pending seed = %+v (all=%+v)", key, s, pending)
		}
	}
	cfgText, _ := os.ReadFile(cfgPath)
	for _, want := range []string{"section-seed", "nested-seed"} {
		if !strings.Contains(string(cfgText), want) {
			t.Fatalf("seed %q not applied to config: %q", want, cfgText)
		}
	}

	// Binding helper lookup directly verifies dotted lookup semantics.
	doc := map[string]any{"section": map[string]any{"key": ""}}
	if v, ok := lookupConfigValue(doc, "section.key"); !ok || v != "" {
		t.Fatalf("lookupConfigValue(section.key) = %v, %v", v, ok)
	}
	if _, ok := lookupConfigValue(doc, "nested.key"); ok {
		t.Fatal("lookupConfigValue matched absent nested.key")
	}

}

// TestDescriptorViewRejectedMetadata pins how incompatibility metadata is
// projected for multi-artifact descriptors.
func TestDescriptorViewRejectedMetadata(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
	})
	archive := filepath.Join(e.parent, "assets", "voice-a.tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{{Name: "model.bin", Data: []byte("x"), Mode: 0o644}})
	data, _ := os.ReadFile(archive)
	url := serveFixtureAssets(t, filepath.Dir(archive)) + "/" + filepath.Base(archive)
	cxx := "3.4.25"
	newArt := CatalogArtifact{
		Variant: "linux-glibc-239", OS: "linux", Arch: "amd64", URL: url,
		SHA256: sha256HexBytes(data), Size: int64(len(data)), Format: "tar.gz",
		HostRequirements: hostcompat.HostRequirements{
			OS: "linux", Arch: "amd64",
			Libc:       &hostcompat.LibcRequirement{Type: "glibc", MinVersion: "2.39"},
			GLIBCXXMax: &cxx, KernelMin: "6.1", BundledLibs: []string{},
		},
	}
	oldArt := newArt
	oldArt.Variant = "linux-glibc-231"
	oldArt.Size = int64(len(data)) + 7
	oldArt.HostRequirements.Libc = &hostcompat.LibcRequirement{Type: "glibc", MinVersion: "2.31"}
	oldArt.HostRequirements.KernelMin = "5.10"
	desc := genericAssetDescriptor(t, "voice-a", "1.0.0", archive, url, func(d *CatalogAssetDescriptor) {
		// First artifact is the incompatible one; second one is also
		// incompatible on this host so the view reports conflict.
		d.Artifacts = []CatalogArtifact{newArt, oldArt}
	})
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle}, Assets: []CatalogAssetDescriptor{desc},
	})
	index, _, _ := e.catalog(cat, true)
	host := hostcompat.HostProfile{OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.30", GLIBCXXMax: "3.4.30", Kernel: "6.6.12"}
	hostCopy := host
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = &hostCopy })
	if _, err := mgr.Install(t.Context(), InstallRequest{Name: "custom", Version: "1.0.0", NoAssets: true}); err != nil {
		t.Fatalf("install engine: %v", err)
	}
	list, err := ListAssets(t.Context(), mgr, AssetListRequest{Engine: "custom"})
	requireNoError(t, err, "list asset")
	if len(list.Assets) != 1 {
		t.Fatalf("list = %+v", list.Assets)
	}
	v := list.Assets[0]
	if v.Compatible || v.State != AssetStateConflict || len(v.Unmet) != 2 {
		t.Fatalf("incompatible view = %+v", v)
	}
	// Rejection metadata must come from the actual rejected artifact in
	// deterministic candidate order (oldest first: linux-glibc-231), not the
	// unsorted artifacts[0] entry.
	if v.HostRequirements == nil || v.HostRequirements.Libc == nil || v.HostRequirements.Libc.MinVersion != "2.31" {
		t.Fatalf("rejected view host requirements = %+v", v.HostRequirements)
	}
	if v.Variant != "linux-glibc-231" || v.Size != int64(len(data))+7 {
		t.Fatalf("rejected view variant/size = %s/%d", v.Variant, v.Size)
	}
	var raw map[string]any
	wrapped, werr := json.Marshal(v)
	if werr != nil {
		t.Fatalf("marshal view: %v", werr)
	}
	if err := json.Unmarshal(wrapped, &raw); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	for _, key := range []string{"compatible", "rejected", "unmet", "host_requirements", "variant", "size", "state"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("view JSON missing additive key %q: %v", key, raw)
		}
	}
}

type sePhase3Signaler struct {
	calls atomic.Int32
	pid   atomic.Int32
	sig   atomic.Int32
}

func (s *sePhase3Signaler) Signal(pid int, sig syscall.Signal) error {
	s.calls.Add(1)
	s.pid.Store(int32(pid))
	s.sig.Store(int32(sig))
	return nil
}

// TestFreshInstallAssetSingleDeferredReload independently pins that a fresh
// plugin install that applies catalog assets emits exactly one deferred reload
// signal for the running daemon, not one per transaction step.
func TestFreshInstallAssetSingleDeferredReload(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	rt := e.writeRuntimeFixture(t, 1)
	sig := &sePhase3Signaler{}
	mgr := w.manager(func(o *Options) {
		o.EUID = os.Geteuid()
		o.Signaler = sig
		o.NoWait = true
	})
	res, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, Yes: true,
	})
	requireNoError(t, err, "fresh install with asset")
	if !res.Changed || res.Reload == nil || !res.Reload.Attempted || res.Reload.ExitCode != 0 {
		t.Fatalf("install result = %+v reload=%+v", res, res.Reload)
	}
	if res.Reload.Reason != "reload requested (--no-wait)" {
		t.Fatalf("reload reason = %q", res.Reload.Reason)
	}
	if got := sig.calls.Load(); got != 1 {
		t.Fatalf("reload signal count = %d, want 1", got)
	}
	if got := syscall.Signal(sig.sig.Load()); got != syscall.SIGHUP {
		t.Fatalf("reload signal = %v, want SIGHUP", got)
	}
	if got := int(sig.pid.Load()); got != rt.PID {
		t.Fatalf("reload pid = %d, want %d", got, rt.PID)
	}
	if len(res.Assets) != 1 || res.Assets[0].Action != "install" || !res.Assets[0].Installed {
		t.Fatalf("asset actions = %+v", res.Assets)
	}
	if !pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "voice-small", "model.bin")) {
		t.Fatal("asset not installed")
	}
	cfg, rerr := os.ReadFile(e.paths.EngineConfigPath("custom"))
	requireNoError(t, rerr, "read seeded runtime config")
	if _, ok := decodeConfigMap(cfg)["data_path"]; !ok {
		t.Fatal("asset seed missing from runtime config")
	}
}

// TestFreshInstallRecommendedAssetBundledPrecondition guards the fresh-install
// transaction: the asset phase must preflight bundled runtime requirements
// against the just-installed plugin layout, not an empty directory. A schema-2
// plugin bundling a native library and a recommended catalog asset must
// install both in one transaction with no pending journal.
func TestFreshInstallRecommendedAssetBundledPrecondition(t *testing.T) {
	e := newTestEnv(t)
	rt := &ManifestRuntime{Requirements: []Requirement{
		{ID: "native_lib", Kind: "library", ProvidedBy: []string{"bundled"}, BundledPath: "lib/libFixture.so.5"},
		{ID: "voices", Kind: "data_dir", ConfigKey: "data_path", ProvidedBy: []string{"system", "user", "catalog"}},
	}}
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(),
		Assets: genericAssetsManifest(), Runtime: rt,
		Extras: map[string]tarFixtureFile{
			"lib/libFixture.so.5": {Data: []byte("bundled library"), Mode: 0o644},
		},
	})
	archive := filepath.Join(e.parent, "assets", "voices-1.0.0.tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{
		{Name: "model.bin", Data: []byte("model-1"), Mode: 0o644},
	})
	base := serveFixtureAssets(t, filepath.Join(e.parent, "assets"))
	desc := genericAssetDescriptor(t, "voices", "1.0.0", archive, base+"/"+filepath.Base(archive), func(d *CatalogAssetDescriptor) {
		d.Recommended = true
	})
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle},
		Assets:   []CatalogAssetDescriptor{desc},
	})
	idx, _, _ := e.catalog(cat, true)
	mgr := catalogMgr(e, idx, func(o *Options) { o.Host = genericTestHost() })
	res, err := mgr.Install(t.Context(), InstallRequest{File: bundle, Yes: true})
	requireNoError(t, err, "fresh install with bundled requirement and recommended asset")
	if len(res.Assets) != 1 || res.Assets[0].Action != "install" || !res.Assets[0].Installed {
		t.Fatalf("asset actions = %+v", res.Assets)
	}
	if !pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "voices", "model.bin")) {
		t.Fatal("recommended asset not installed")
	}
	if pathExists(e.paths.PluginJournal()) {
		t.Fatal("fresh install left a pending plugin journal")
	}
	ledger, ok, lerr := LoadLedger(e.paths, "custom")
	if lerr != nil || !ok || ledger.Active != "1.0.0" {
		t.Fatalf("plugin ledger after fresh install = %+v ok=%v err=%v", ledger, ok, lerr)
	}
	rtFile := filepath.Join(versionDir(mgr, "custom", "1.0.0"), "lib", "libFixture.so.5")
	if !pathExists(rtFile) {
		t.Fatalf("bundled library missing at %s", rtFile)
	}
}

func TestSelectAssetForHostRejectsStructLiteralMissingMandatoryFields(t *testing.T) {
	host := hostcompat.HostProfile{OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36", GLIBCXXMax: "3.4.30", Kernel: "6.6.12"}
	asset := CatalogAsset{
		Variant: "native", OS: "linux", Arch: "amd64", URL: "https://example.test/plugin.tar.gz",
		SHA256: strings.Repeat("a", 64), Size: 10, Format: "tar.gz",
		// Struct literal omits mandatory glibcxx_max/bundled_libs presence.
		HostRequirements: &hostcompat.HostRequirements{OS: "linux", Arch: "amd64"},
	}
	cv := &CatalogVersion{PluginVersion: "1.0.0", Assets: []CatalogAsset{asset}}
	chosen, sel, _, err := SelectAssetForHost(cv, host, "")
	if err == nil || chosen != nil {
		t.Fatalf("struct literal selected: chosen=%+v err=%v", chosen, err)
	}
	var se *hostcompat.SelectionError
	if !errors.As(err, &se) || sel == nil || len(sel.Rejected) == 0 ||
		!strings.Contains(strings.Join(sel.Rejected[0].Unmet, ","), "glibcxx_max is required") {
		t.Fatalf("struct literal rejection = %+v err=%v", sel, err)
	}
}

func TestVersionAssetViewRejectedMetadataUsesRejectedArtifact(t *testing.T) {
	host := hostcompat.HostProfile{OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.30", GLIBCXXMax: "3.4.25", Kernel: "5.10"}
	mk := func(variant, url string, size int64, min string) CatalogAsset {
		return CatalogAsset{
			Variant: variant, OS: "linux", Arch: "amd64", URL: url,
			SHA256: strings.Repeat("b", 64), Size: size, Format: "tar.gz",
			HostRequirements: mustHostReq(t, `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.25","bundled_libs":[],"libc":{"type":"glibc","min_version":"`+min+`"}}`),
		}
	}
	// Deliberately place the later-ordered artifact first in raw catalog order.
	oldArt := mk("alpha", "https://example.test/alpha.tar.gz", 11, "2.31")
	newArt := mk("zeta", "https://example.test/zeta.tar.gz", 99, "2.39")
	cv := &CatalogVersion{PluginVersion: "1.0.0", Assets: []CatalogAsset{newArt, oldArt}}
	v := versionAssetView(host, "custom", "1.0.0", cv, "Custom", "desc")
	if v.Compatible || v.Variant != "alpha" || v.Size != 11 ||
		v.SourceURL != "https://example.test/alpha.tar.gz" ||
		v.HostRequirements == nil || v.HostRequirements.Libc == nil || v.HostRequirements.Libc.MinVersion != "2.31" {
		t.Fatalf("version rejected view = %+v (host=%+v)", v, v.HostRequirements)
	}
}

func TestFreshInstallRecommendedOptionErrorPropagates(t *testing.T) {
	reqWorld := newRequiredOptionWorld(t)
	_, err := reqWorld.mgr.Install(t.Context(), InstallRequest{Name: "custom", Version: "1.0.0"})
	if err == nil || !strings.Contains(err.Error(), "asset voice-small") ||
		!strings.Contains(err.Error(), `install option "model_tag" is required`) {
		t.Fatalf("install error = %v", err)
	}
	assertExitCode(t, err, configedit.ExitValidation)
	if pathExists(versionDir(reqWorld.mgr, "custom", "1.0.0")) {
		t.Fatal("failed recommended option install committed version dir")
	}
	if _, jerr := os.ReadFile(reqWorld.e.paths.PluginJournal()); jerr == nil {
		t.Fatal("failed recommended option install left journal")
	}
}
