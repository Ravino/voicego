package pluginmgr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
)

func validGenericCatalog(t *testing.T) (*testEnv, *Catalog) {
	t.Helper()
	e := newTestEnv(t)
	archive := filepath.Join(e.parent, "asset.tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{{Name: "model.bin", Data: []byte("model"), Mode: 0o644}})
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
	})
	desc := genericAssetDescriptor(t, "voice-small", "1.0.0", archive, "http://127.0.0.1:1/asset.tar.gz", nil)
	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key: "custom", PublisherKey: e.pubB64, SourceRepo: "https://example.test/repo",
		Versions: map[string]string{"1.0.0": bundle}, Assets: []CatalogAssetDescriptor{desc},
	})
	return e, useRemoteCatalogAssets(cat)
}

func catalogJSONMap(t *testing.T, cat *Catalog) map[string]any {
	t.Helper()
	data, err := json.Marshal(cat)
	requireNoError(t, err, "marshal catalog")
	var m map[string]any
	requireNoError(t, json.Unmarshal(data, &m), "unmarshal catalog map")
	return m
}

func pluginMap(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	p, ok := m["plugins"].(map[string]any)[key].(map[string]any)
	if !ok {
		t.Fatalf("plugin %q missing", key)
	}
	return p
}

func firstAssetMap(t *testing.T, p map[string]any) map[string]any {
	t.Helper()
	assets, ok := p["assets"].([]any)
	if !ok || len(assets) == 0 {
		t.Fatal("plugin assets missing")
	}
	return assets[0].(map[string]any)
}

func firstArtifactMap(t *testing.T, a map[string]any) map[string]any {
	t.Helper()
	arts := a["artifacts"].([]any)
	return arts[0].(map[string]any)
}

func parseMutatedCatalogJSON(t *testing.T, mutate func(map[string]any)) error {
	t.Helper()
	_, cat := validGenericCatalog(t)
	m := catalogJSONMap(t, cat)
	mutate(m)
	data, err := json.Marshal(m)
	requireNoError(t, err, "marshal mutated catalog")
	_, perr := ParseCatalog(data)
	return perr
}

func TestCatalogV2StrictHostAndLicenseValidation(t *testing.T) {
	_, baseCat := validGenericCatalog(t)
	baseData, err := json.Marshal(baseCat)
	requireNoError(t, err, "marshal valid catalog")
	if _, err := ParseCatalog(baseData); err != nil {
		t.Fatalf("valid schema-2 catalog rejected: %v", err)
	}

	cases := map[string]func(map[string]any){
		"record style descriptor ok": func(m map[string]any) {
			p := pluginMap(t, m, "custom")
			a := firstAssetMap(t, p)
			a["description"] = "still generic"
		},
		"v1 catalog schema":        func(m map[string]any) { m["schema_version"] = 1 },
		"bad asset contract":       func(m map[string]any) { m["asset_contract_version"] = 2 },
		"bad manifest requirement": func(m map[string]any) { m["requires_manifest_schema"] = 1 },
		"unknown root field":       func(m map[string]any) { m["runtime_config"] = map[string]any{} },
		"unknown plugin field": func(m map[string]any) {
			pluginMap(t, m, "custom")["seeds"] = []any{}
		},
		"unknown descriptor field": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["runtime_key"] = "voice"
		},
		"missing license": func(m map[string]any) {
			delete(firstAssetMap(t, pluginMap(t, m, "custom")), "license")
		},
		"empty license": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["license"] = " "
		},
		"bad license class": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["license_class"] = "proprietary"
		},
		"missing license url": func(m map[string]any) {
			delete(firstAssetMap(t, pluginMap(t, m, "custom")), "license_url")
		},
		"bad license url": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["license_url"] = "ftp://example.test/x"
		},
		"missing source": func(m map[string]any) {
			delete(firstAssetMap(t, pluginMap(t, m, "custom")), "source_url")
		},
		"missing source revision": func(m map[string]any) {
			delete(firstAssetMap(t, pluginMap(t, m, "custom")), "source_revision")
		},
		"missing build recipe": func(m map[string]any) {
			delete(firstAssetMap(t, pluginMap(t, m, "custom")), "build_recipe")
		},
		"bad asset id": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["id"] = "../evil"
		},
		"bad requires_plugin": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["requires_plugin"] = "garbage"
		},
		"bad min voicego": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["min_voicego"] = "x"
		},
		"bad requires ref": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["requires"] = []any{"../x"}
		},
		"duplicate requires ref": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["requires"] = []any{"a", "a"}
		},
		"traversal install path": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["install_path"] = "../evict"
		},
		"unknown marker kind": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["kind"] = "BadKind"
		},
		"empty artifacts": func(m map[string]any) {
			firstAssetMap(t, pluginMap(t, m, "custom"))["artifacts"] = []any{}
		},
		"unknown artifact field": func(m map[string]any) {
			firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["install_options"] = map[string]any{}
		},
		"missing host requirements": func(m map[string]any) {
			delete(firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom"))), "host_requirements")
		},
		"unknown host requirement field": func(m map[string]any) {
			hr := firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["host_requirements"].(map[string]any)
			hr["glibc_min"] = "2.30"
		},
		"data artifact with libc": func(m map[string]any) {
			hr := firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["host_requirements"].(map[string]any)
			hr["libc"] = map[string]any{"type": "glibc", "min_version": "2.36"}
		},
		"data artifact os arch mismatch": func(m map[string]any) {
			hr := firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["host_requirements"].(map[string]any)
			hr["os"] = "linux"
		},
		"native missing glibcxx_max": func(m map[string]any) {
			hr := firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["host_requirements"].(map[string]any)
			hr["os"] = "linux"
			hr["arch"] = "amd64"
			hr["bundled_libs"] = []any{}
		},
		"native missing bundled_libs": func(m map[string]any) {
			hr := firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["host_requirements"].(map[string]any)
			hr["os"] = "linux"
			hr["arch"] = "amd64"
			hr["glibcxx_max"] = nil
		},
		"native bad libc type": func(m map[string]any) {
			hr := firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["host_requirements"].(map[string]any)
			hr["os"] = "linux"
			hr["arch"] = "amd64"
			hr["glibcxx_max"] = nil
			hr["bundled_libs"] = []any{}
			hr["libc"] = map[string]any{"type": "bogus", "min_version": "2.36"}
		},
		"native bad libc version": func(m map[string]any) {
			hr := firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["host_requirements"].(map[string]any)
			hr["os"] = "linux"
			hr["arch"] = "amd64"
			hr["glibcxx_max"] = nil
			hr["bundled_libs"] = []any{}
			hr["libc"] = map[string]any{"type": "glibc", "min_version": "2"}
		},
		"native bad kernel": func(m map[string]any) {
			hr := firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["host_requirements"].(map[string]any)
			hr["os"] = "linux"
			hr["arch"] = "amd64"
			hr["glibcxx_max"] = nil
			hr["bundled_libs"] = []any{}
			hr["kernel_min"] = "6.x"
		},
		"native bundles glibc": func(m map[string]any) {
			hr := firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["host_requirements"].(map[string]any)
			hr["os"] = "linux"
			hr["arch"] = "amd64"
			hr["glibcxx_max"] = nil
			hr["bundled_libs"] = []any{"libc.so.6"}
		},
		"bad artifact format": func(m map[string]any) {
			firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["format"] = "zip"
		},
		"url suffix mismatch": func(m map[string]any) {
			firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["url"] = "http://127.0.0.1:1/asset.tar.bz2"
		},
		"bad artifact sha": func(m map[string]any) {
			firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["sha256"] = "xyz"
		},
		"bad artifact size": func(m map[string]any) {
			firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["size"] = 0
		},
		"bad layout pin": func(m map[string]any) {
			firstArtifactMap(t, firstAssetMap(t, pluginMap(t, m, "custom")))["layout"] = "shell_script"
		},
		"duplicate artifact": func(m map[string]any) {
			a := firstAssetMap(t, pluginMap(t, m, "custom"))
			arts := a["artifacts"].([]any)
			a["artifacts"] = append(arts, arts[0])
		},
		"duplicate descriptor": func(m map[string]any) {
			p := pluginMap(t, m, "custom")
			assets := p["assets"].([]any)
			p["assets"] = append(assets, assets[0])
		},
		"self requires": func(m map[string]any) {
			a := firstAssetMap(t, pluginMap(t, m, "custom"))
			a["requires"] = []any{a["id"]}
		},
		"self conflicts": func(m map[string]any) {
			a := firstAssetMap(t, pluginMap(t, m, "custom"))
			a["conflicts"] = []any{a["id"]}
		},
		"self replaces": func(m map[string]any) {
			a := firstAssetMap(t, pluginMap(t, m, "custom"))
			a["replaces"] = []any{a["id"]}
		},
		"requires conflicts overlap": func(m map[string]any) {
			a := firstAssetMap(t, pluginMap(t, m, "custom"))
			a["requires"] = []any{"other"}
			a["conflicts"] = []any{"other"}
		},
		"conflicts replaces overlap": func(m map[string]any) {
			a := firstAssetMap(t, pluginMap(t, m, "custom"))
			a["conflicts"] = []any{"other"}
			a["replaces"] = []any{"other"}
		},
		"requires cycle": func(m map[string]any) {
			p := pluginMap(t, m, "custom")
			a := firstAssetMap(t, p)
			a["requires"] = []any{"other"}
			raw, err := json.Marshal(a)
			if err != nil {
				t.Fatal(err)
			}
			var b map[string]any
			if err := json.Unmarshal(raw, &b); err != nil {
				t.Fatal(err)
			}
			b["id"] = "other"
			b["display_name"] = "Other"
			b["install_path"] = "other"
			b["requires"] = []any{a["id"]}
			p["assets"] = append(p["assets"].([]any), b)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			err := parseMutatedCatalogJSON(t, mutate)
			if name == "record style descriptor ok" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("invalid catalog accepted")
			}
			assertExitCode(t, err, configedit.ExitValidation)
		})
	}
}

func TestCatalogV2AcceptsUnknownAndNonfreeLicenseClasses(t *testing.T) {
	for _, class := range []string{"free", "nonfree", "unknown"} {
		t.Run(class, func(t *testing.T) {
			err := parseMutatedCatalogJSON(t, func(m map[string]any) {
				firstAssetMap(t, pluginMap(t, m, "custom"))["license_class"] = class
			})
			if err != nil {
				t.Fatalf("license class %q rejected: %v", class, err)
			}
		})
	}
}

func TestCatalogV2DescriptorManifestCrossValidation(t *testing.T) {
	e := newTestEnv(t)
	archive := filepath.Join(e.parent, "asset.tar.gz")
	writeTarGzFixture(t, archive, []tarFixtureFile{{Name: "model.bin", Data: []byte("model"), Mode: 0o644}})
	desc := genericAssetDescriptor(t, "voice-small", "1.0.0", archive, "https://example.test/asset.tar.gz", nil)
	desc.Artifacts[0].HostRequirements = hostcompat.HostRequirements{OS: "any", Arch: "any"}
	manifest := &Manifest{SchemaVersion: ManifestSchemaVersion, PluginVersion: "1.0.0", Assets: genericAssetsManifest()}

	if err := ValidatePluginAssetsAgainstManifest([]CatalogAssetDescriptor{desc}, manifest, "custom", "2.7.0"); err != nil {
		t.Fatalf("valid descriptor rejected: %v", err)
	}
	v1 := &Manifest{SchemaVersion: ManifestSchemaVersionV1, PluginVersion: "1.0.0"}
	if err := ValidatePluginAssetsAgainstManifest([]CatalogAssetDescriptor{desc}, v1, "custom", "2.7.0"); err != nil {
		t.Fatalf("schema-1 manifest with catalog descriptors rejected: %v", err)
	}
	if got := applicableAssetDescriptors([]CatalogAssetDescriptor{desc}, v1, "2.7.0"); len(got) != 0 {
		t.Fatalf("schema-1 applicable descriptors = %+v", got)
	}
	// Descriptors for other plugin versions (or requiring a newer voicego) are
	// not applicable and must not fail validation of matching descriptors.
	otherVersion := desc
	otherVersion.ID = "voice-future"
	otherVersion.RequiresPlugin = ">=2.0.0 <3.0.0"
	otherHost := desc
	otherHost.ID = "voice-newer-host"
	otherHost.MinVoicego = "9.0.0"
	if err := ValidatePluginAssetsAgainstManifest([]CatalogAssetDescriptor{desc, otherVersion, otherHost}, manifest, "custom", "2.7.0"); err != nil {
		t.Fatalf("multi-version descriptors rejected: %v", err)
	}
	applicable := applicableAssetDescriptors([]CatalogAssetDescriptor{desc, otherVersion, otherHost}, manifest, "2.7.0")
	if len(applicable) != 1 || applicable[0].ID != desc.ID {
		t.Fatalf("applicable descriptors = %+v", applicable)
	}
	if err := ValidatePluginAssetsAgainstManifest([]CatalogAssetDescriptor{otherVersion, otherHost}, manifest, "custom", "2.7.0"); err == nil {
		t.Fatal("schema-2 manifest without applicable descriptors accepted")
	}
	assertExitCode(t, ValidatePluginAssetsAgainstManifest(nil, nil, "custom", "2.7.0"), configedit.ExitValidation)
	if err := ValidatePluginAssetsAgainstManifest(nil, v1, "custom", "2.7.0"); err != nil {
		t.Fatalf("schema-1 manifest without descriptors rejected: %v", err)
	}
	if err := ValidatePluginAssetsAgainstManifest(nil, manifest, "custom", "2.7.0"); err == nil {
		t.Fatal("schema-2 manifest without descriptors accepted")
	}
	if err := ValidatePluginAssetsAgainstManifest([]CatalogAssetDescriptor{desc}, &Manifest{SchemaVersion: ManifestSchemaVersion, PluginVersion: "1.0.0"}, "custom", "2.7.0"); err == nil {
		t.Fatal("schema-2 manifest without assets accepted")
	}

	mut := func(fn func(*CatalogAssetDescriptor)) error {
		d := desc
		d.Artifacts = append([]CatalogArtifact(nil), desc.Artifacts...)
		fn(&d)
		return ValidatePluginAssetsAgainstManifest([]CatalogAssetDescriptor{d}, manifest, "custom", "2.7.0")
	}
	if err := mut(func(d *CatalogAssetDescriptor) { d.Kind = "other" }); err == nil {
		t.Fatal("undeclared kind accepted")
	}
	if err := mut(func(d *CatalogAssetDescriptor) { d.RequiresPlugin = ">=2.0.0" }); err == nil {
		t.Fatal("requires_plugin mismatch accepted")
	}
	if err := mut(func(d *CatalogAssetDescriptor) { d.MinVoicego = "9.0.0" }); err == nil {
		t.Fatal("too-new min_voicego accepted")
	}
	if err := mut(func(d *CatalogAssetDescriptor) { d.InstallPath = "nested/path" }); err == nil {
		t.Fatal("nested install_path accepted for component policy")
	}
	if err := mut(func(d *CatalogAssetDescriptor) { d.InstallPath = "../evil" }); err == nil {
		t.Fatal("traversal install_path accepted")
	}
	if err := mut(func(d *CatalogAssetDescriptor) {
		d.Artifacts[0].Layout = json.RawMessage(`"piper_voices"`)
	}); err == nil {
		t.Fatal("layout pin mismatch accepted")
	}
	if err := mut(func(d *CatalogAssetDescriptor) {
		d.Artifacts[0].Layout = json.RawMessage(`"generic_tree"`)
	}); err != nil {
		t.Fatalf("matching layout pin rejected: %v", err)
	}
	// Layout pins may refine required patterns but must never drop manifest
	// required patterns or change forbidden patterns.
	pinLayout := func(pin string) error {
		d := desc
		d.Artifacts = append([]CatalogArtifact(nil), desc.Artifacts...)
		d.Artifacts[0].Layout = json.RawMessage(pin)
		m := &Manifest{SchemaVersion: ManifestSchemaVersion, PluginVersion: "1.0.0", Assets: genericAssetsManifest()}
		k := m.Assets.Kinds["voices"]
		k.Layout = ManifestAssetLayout{Validator: "generic_tree", Required: []string{"*.onnx"}, Forbidden: []string{"*.tmp"}}
		m.Assets.Kinds["voices"] = k
		return ValidatePluginAssetsAgainstManifest([]CatalogAssetDescriptor{d}, m, "custom", "2.7.0")
	}
	if err := pinLayout(`{"validator":"generic_tree","required":["*.onnx","*.bin"],"forbidden":["*.tmp"]}`); err != nil {
		t.Fatalf("refining layout pin rejected: %v", err)
	}
	if err := pinLayout(`{"validator":"generic_tree","required":["*.bin"]}`); err == nil {
		t.Fatal("layout pin dropping required pattern accepted")
	}
	if err := pinLayout(`{"validator":"generic_tree","required":[]}`); err == nil {
		t.Fatal("layout pin with explicit empty required patterns accepted")
	}
	if err := pinLayout(`{"validator":"generic_tree","required":["*.onnx"],"forbidden":["*.other"]}`); err == nil {
		t.Fatal("layout pin changing forbidden patterns accepted")
	}
	if err := pinLayout(`{"validator":"generic_tree","required":["*.onnx"],"forbidden":[]}`); err == nil {
		t.Fatal("layout pin with explicit empty forbidden patterns accepted")
	}
	if err := pinLayout(`"generic_tree"`); err != nil {
		t.Fatalf("validator-only layout pin rejected: %v", err)
	}
	// effectiveLayout applies the same refinement rules on the execution path.
	env := &assetEnv{}
	k := genericAssetsManifest().Kinds["voices"]
	k.Layout = ManifestAssetLayout{Validator: "generic_tree", Required: []string{"*.onnx"}, Forbidden: []string{"*.tmp"}}
	art := desc.Artifacts[0]
	art.Layout = json.RawMessage(`{"validator":"generic_tree","required":["*.bin"]}`)
	if _, err := env.effectiveLayout(desc, k, art); err == nil {
		t.Fatal("effectiveLayout accepted pin dropping manifest required pattern")
	}
	art.Layout = json.RawMessage(`{"validator":"generic_tree","required":["*.onnx","*.bin"],"forbidden":["*.tmp"]}`)
	layout, err := env.effectiveLayout(desc, k, art)
	requireNoError(t, err, "effectiveLayout refinement")
	if len(layout.Required) != 2 || len(layout.Forbidden) != 1 || layout.Forbidden[0] != "*.tmp" {
		t.Fatalf("effective layout = %+v", layout)
	}
	art.Layout = json.RawMessage(`{"validator":"generic_tree","required":["*.onnx"],"forbidden":["*.other"]}`)
	if _, err := env.effectiveLayout(desc, k, art); err == nil {
		t.Fatal("effectiveLayout accepted pin changing forbidden patterns")
	}
	// Ensure fixtures cleaned up and no ambient files touched.
	_ = os.RemoveAll(e.parent)
}
