package pluginmgr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	enginehost "voicego/internal/plugin"
)

func dataSeedSchema(keys ...string) *enginehost.PluginConfigSchema {
	fields := []enginehost.PluginConfigField{{Key: "voice", Type: "string"}}
	for _, key := range keys {
		fields = append(fields, enginehost.PluginConfigField{Key: key, Type: "string"})
	}
	return &enginehost.PluginConfigSchema{Schema: 1, Fields: fields}
}

func newDataSeedWorld(t *testing.T, req Requirement, runtimeKey, assetID, installPath, template string, schema *enginehost.PluginConfigSchema) (*testEnv, *Manager) {
	t.Helper()
	e := newTestEnv(t)
	assets := &ManifestAssets{
		ContractVersion: AssetContractVersion,
		Kinds: map[string]ManifestAssetKind{
			"data": {
				Class:   AssetClassData,
				Display: ManifestAssetDisplay{Singular: "data pack", Plural: "data packs"},
				Binding: ManifestAssetBinding{
					Requirement: req.ID, RuntimeKey: runtimeKey,
					Root: BindingRootData, PathPolicy: PathPolicyComp,
				},
				Layout: ManifestAssetLayout{Validator: "generic_tree"},
			},
		},
	}
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: template, Schema: schema, Assets: assets,
		Runtime: &ManifestRuntime{Requirements: []Requirement{req}},
	})
	dir := filepath.Join(e.parent, "assets")
	requireNoError(t, os.MkdirAll(dir, 0o700), "mkdir assets")
	index, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{{
		id: assetID, version: "1.0.0", content: "payload",
		mutate: func(d *CatalogAssetDescriptor) {
			d.Kind = "data"
			d.InstallPath = installPath
		},
	}})
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	return e, mgr
}

func newfonDataRequirement(optional bool) Requirement {
	return Requirement{
		ID: "newfon_data", Kind: "data", ConfigKey: "data_path",
		ProvidedBy: []string{"catalog", "user"}, Optional: optional,
	}
}

func espeakNGDataRequirement() Requirement {
	return Requirement{
		ID: "espeak_ng_data", Kind: "voice_data", ConfigKey: "voice_data_path",
		ProvidedBy: []string{"system", "user", "catalog"}, Optional: false,
	}
}

func TestRequirementDataOptionalAndDirectorySemantics(t *testing.T) {
	manifestFor := func(req Requirement) *Manifest {
		return &Manifest{Runtime: &ManifestRuntime{Requirements: []Requirement{req}}}
	}
	cfgOf := func(path string) []byte {
		return []byte("data_path = \"" + path + "\"\n")
	}

	t.Run("optional missing passes with warning status", func(t *testing.T) {
		rep, err := PreflightRequirements(manifestFor(newfonDataRequirement(true)), "", cfgOf(""), os.Getenv)
		requireNoError(t, err, "optional data requirement")
		if len(rep.Missing) != 0 || len(rep.Requirements) != 1 {
			t.Fatalf("report = %+v", rep)
		}
		st := rep.Requirements[0]
		if !st.Optional || st.Satisfied {
			t.Fatalf("status = %+v, want unsatisfied optional", st)
		}
	})

	t.Run("required missing fails", func(t *testing.T) {
		rep, err := PreflightRequirements(manifestFor(newfonDataRequirement(false)), "", cfgOf(""), os.Getenv)
		if err == nil || !strings.Contains(err.Error(), "runtime requirement newfon_data is not satisfied") {
			t.Fatalf("error = %v, want unsatisfied required data", err)
		}
		if rep == nil || len(rep.Missing) != 1 || rep.Missing[0].ID != "newfon_data" {
			t.Fatalf("report = %+v", rep)
		}
	})

	t.Run("placeholder counts as unset", func(t *testing.T) {
		rep, err := PreflightRequirements(manifestFor(newfonDataRequirement(false)), "", cfgOf("/PATH/TO/rulex-data"), os.Getenv)
		if err == nil || !strings.Contains(err.Error(), "runtime requirement newfon_data is not satisfied") {
			t.Fatalf("placeholder error = %v", err)
		}
		if rep.Requirements[0].Path != "" || rep.Requirements[0].Satisfied {
			t.Fatalf("placeholder status = %+v", rep.Requirements[0])
		}
	})

	t.Run("directory satisfies", func(t *testing.T) {
		dir := t.TempDir()
		rep, err := PreflightRequirements(manifestFor(newfonDataRequirement(false)), "", cfgOf(dir), os.Getenv)
		requireNoError(t, err, "directory data requirement")
		st := rep.Requirements[0]
		if !st.Satisfied || st.Path != dir {
			t.Fatalf("directory status = %+v", st)
		}
	})

	t.Run("regular file rejected for data requirement", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "not-a-directory")
		requireNoError(t, os.WriteFile(f, []byte("x"), 0o600), "write regular file")
		rep, err := PreflightRequirements(manifestFor(newfonDataRequirement(true)), "", cfgOf(f), os.Getenv)
		requireNoError(t, err, "optional regular file data requirement")
		if rep.Requirements[0].Satisfied {
			t.Fatalf("regular file satisfied data requirement: %+v", rep.Requirements[0])
		}
		_, err = PreflightRequirements(manifestFor(newfonDataRequirement(false)), "", cfgOf(f), os.Getenv)
		if err == nil || !strings.Contains(err.Error(), "runtime requirement newfon_data is not satisfied") {
			t.Fatalf("required regular file error = %v", err)
		}
	})

	t.Run("regular file still satisfies library requirement", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "libfoo.so")
		requireNoError(t, os.WriteFile(f, []byte("x"), 0o600), "write library")
		req := Requirement{ID: "libfoo", Kind: "library", ConfigKey: "data_path", ProvidedBy: []string{"user"}}
		rep, err := PreflightRequirements(manifestFor(req), "", cfgOf(f), os.Getenv)
		requireNoError(t, err, "library file requirement")
		if !rep.Requirements[0].Satisfied {
			t.Fatalf("library status = %+v", rep.Requirements[0])
		}
	})

	t.Run("staged catalog provider satisfies required data", func(t *testing.T) {
		staged := t.TempDir()
		req := newfonDataRequirement(false)
		opts := PreflightOptions{CatalogProviders: map[string]PreflightCatalogProvider{
			req.ID: {Requirement: req.ID, Root: staged, AssetIDs: []string{"newfon-rulex-data"}, Staged: true},
		}}
		for _, placeholder := range []string{"", "/PATH/TO/rulex-data", "<data-dir>"} {
			rep, err := PreflightRequirementsWithOptions(manifestFor(req), "", cfgOf(placeholder), os.Getenv, opts)
			requireNoError(t, err, "staged provider placeholder "+placeholder)
			st := rep.Requirements[0]
			if !st.Satisfied || st.Path != staged || st.Detail != "staged catalog asset" {
				t.Fatalf("staged provider status = %+v", st)
			}
		}
	})
}

func TestFreshInstallOptionalDataRequirementWithoutAsset(t *testing.T) {
	template := "voice = \"en\"\ndata_path = \"\"\n"
	e, mgr := newDataSeedWorld(t, newfonDataRequirement(true), "data_path",
		"newfon-rulex-data", "rulex", template, dataSeedSchema("data_path"))
	res, err := mgr.Install(t.Context(), InstallRequest{Name: "custom", Version: "1.0.0", Yes: true})
	requireNoError(t, err, "fresh install optional data without asset")
	if len(res.Assets) != 0 {
		t.Fatalf("unexpected assets selected: %+v", res.Assets)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "optional runtime requirement newfon_data is not satisfied") {
		t.Fatalf("warnings = %v, want optional requirement warning", res.Warnings)
	}
	cfg, err := os.ReadFile(e.paths.EngineConfigPath("custom"))
	requireNoError(t, err, "read config")
	if got := decodeConfigMap(cfg)["data_path"]; got != "" {
		t.Fatalf("data_path = %v, want empty", got)
	}
}

func TestFreshInstallRequiredDataRequirementEnforced(t *testing.T) {
	template := "voice = \"en\"\ndata_path = \"\"\n"
	e, mgr := newDataSeedWorld(t, newfonDataRequirement(false), "data_path",
		"newfon-rulex-data", "rulex", template, dataSeedSchema("data_path"))
	_, err := mgr.Install(t.Context(), InstallRequest{Name: "custom", Version: "1.0.0", Yes: true})
	if err == nil || !strings.Contains(err.Error(), "runtime requirement newfon_data is not satisfied") {
		t.Fatalf("required data install error = %v", err)
	}
	if pathExists(e.paths.EngineConfigPath("custom")) {
		t.Fatal("failed install wrote engine config")
	}
}

func TestFreshInstallDataBindingSeedReplacesBlankAndPlaceholder(t *testing.T) {
	tests := []struct {
		name        string
		req         Requirement
		key         string
		assetID     string
		installPath string
		template    string
		schema      *enginehost.PluginConfigSchema
	}{
		{
			name: "newfon empty", req: newfonDataRequirement(true), key: "data_path",
			assetID: "newfon-rulex-data", installPath: "rulex",
			template: "voice = \"en\"\ndata_path = \"\"\n",
			schema:   dataSeedSchema("data_path", "rulex_dictionary"),
		},
		{
			name: "newfon placeholder", req: newfonDataRequirement(true), key: "data_path",
			assetID: "newfon-rulex-data", installPath: "rulex",
			template: "voice = \"en\"\ndata_path = \"/PATH/TO/rulex-data\"\n",
			schema:   dataSeedSchema("data_path", "rulex_dictionary"),
		},
		{
			name: "newfon angle placeholder", req: newfonDataRequirement(true), key: "data_path",
			assetID: "newfon-rulex-data", installPath: "rulex",
			template: "voice = \"en\"\ndata_path = \"<rulex-data>\"\n",
			schema:   dataSeedSchema("data_path", "rulex_dictionary"),
		},
		{
			name: "espeak-ng empty", req: espeakNGDataRequirement(), key: "voice_data_path",
			assetID: "espeak-ng-data-2.8.0", installPath: "espeak-ng-data",
			template: "voice = \"en\"\nvoice_data_path = \"\"\n",
			schema:   dataSeedSchema("voice_data_path"),
		},
		{
			name: "espeak-ng placeholder", req: espeakNGDataRequirement(), key: "voice_data_path",
			assetID: "espeak-ng-data-2.8.0", installPath: "espeak-ng-data",
			template: "voice = \"en\"\nvoice_data_path = \"/path/to/espeak-ng-data\"\n",
			schema:   dataSeedSchema("voice_data_path"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, mgr := newDataSeedWorld(t, tc.req, tc.key, tc.assetID, tc.installPath, tc.template, tc.schema)
			res, err := mgr.Install(t.Context(), InstallRequest{
				Name: "custom", Version: "1.0.0", Assets: []string{tc.assetID}, Yes: true,
			})
			requireNoError(t, err, "fresh install with data asset")
			if len(res.Assets) != 1 || res.Assets[0].Action != "install" || !res.Assets[0].Installed {
				t.Fatalf("assets = %+v", res.Assets)
			}
			finalRoot := e.paths.EngineDataDir("custom")
			cfg, err := os.ReadFile(e.paths.EngineConfigPath("custom"))
			requireNoError(t, err, "read seeded config")
			if got := decodeConfigMap(cfg)[tc.key]; got != finalRoot {
				t.Fatalf("%s = %v, want engine data root %s (config %s)", tc.key, got, finalRoot, cfg)
			}
			if !pathExists(filepath.Join(finalRoot, tc.installPath, "model.bin")) {
				t.Fatalf("asset tree missing under %s", filepath.Join(finalRoot, tc.installPath))
			}
			ledger, err := LoadAssetLedger(e.paths, "custom")
			requireNoError(t, err, "load asset ledger")
			entry := ledger.Assets[tc.assetID]
			if entry == nil {
				t.Fatalf("ledger missing asset %s", tc.assetID)
			}
			seeded := false
			for _, s := range entry.Seeded {
				if s.RuntimeKey == tc.key && s.Value == finalRoot {
					seeded = true
				}
			}
			if !seeded {
				t.Fatalf("ledger seeds = %+v, want %s=%s", entry.Seeded, tc.key, finalRoot)
			}
		})
	}
}

func TestFreshInstallLegacyRulexDictionaryPlaceholder(t *testing.T) {
	template := "voice = \"en\"\nrulex_dictionary = \"/PATH/TO/rulex.db\"\ndata_path = \"\"\n"
	e, mgr := newDataSeedWorld(t, newfonDataRequirement(true), "data_path",
		"newfon-rulex-data", "rulex", template,
		dataSeedSchema("data_path", "rulex_dictionary"))
	_, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"newfon-rulex-data"}, Yes: true,
	})
	requireNoError(t, err, "fresh install with legacy rulex placeholder")
	cfg, err := os.ReadFile(e.paths.EngineConfigPath("custom"))
	requireNoError(t, err, "read config")
	doc := decodeConfigMap(cfg)
	finalRoot := e.paths.EngineDataDir("custom")
	if doc["data_path"] != finalRoot {
		t.Fatalf("data_path = %v, want %s", doc["data_path"], finalRoot)
	}
	if doc["rulex_dictionary"] != "/PATH/TO/rulex.db" {
		t.Fatalf("rulex_dictionary = %v, want placeholder preserved", doc["rulex_dictionary"])
	}
}

func TestFreshInstallDataBindingConflictRejectsExplicitValue(t *testing.T) {
	template := "voice = \"en\"\ndata_path = \"/srv/explicit-rulex\"\n"
	e, mgr := newDataSeedWorld(t, newfonDataRequirement(true), "data_path",
		"newfon-rulex-data", "rulex", template, dataSeedSchema("data_path"))
	_, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"newfon-rulex-data"}, Yes: true,
	})
	if err == nil || !strings.Contains(err.Error(), "binding conflict") {
		t.Fatalf("explicit binding conflict error = %v", err)
	}
	if pathExists(e.paths.EngineConfigPath("custom")) {
		t.Fatal("conflicting install wrote engine config")
	}
	if pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "rulex")) {
		t.Fatal("conflicting install wrote asset tree")
	}
}
