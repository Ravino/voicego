package pluginmgr

import (
	"archive/tar"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/internal/configedit"
	enginehost "voicego/internal/plugin"
)

func phase2WriteTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func phase2RawEntries(files map[string]string) []rawTarEntry {
	out := make([]rawTarEntry, 0, len(files))
	for rel, body := range files {
		out = append(out, rawTarEntry{hdr: tar.Header{Name: rel}, data: []byte(body)})
	}
	return out
}

func rhvoiceLanguageFiles(lang string) map[string]string {
	return map[string]string{
		"language.info": "name=" + lang + "\nformat=1\n",
		"phonemes.xml":  "<phonemes/>",
		"labelling.xml": "<labelling/>",
		"phrasing.dt":   "phrasing",
		"pitch-mod.dt":  "pitch",
		"ru.fst":        "fst",
	}
}

func rhvoiceVoiceFiles(name, lang string) map[string]string {
	return map[string]string{
		"voice.info":       "name=" + name + "\nlanguage=" + lang + "\nformat=1\n",
		"voice.params":     "params",
		"16000/voice.data": "samples",
	}
}

func espeakDataFiles() map[string]string {
	return map[string]string{
		"phondata":          "phon",
		"phonindex":         "index",
		"phontab":           "tab",
		"phondata-manifest": "manifest",
		"intonations":       "inton",
		"en_dict":           "dict",
		"voices/en":         "voice",
	}
}

func espeakNGDataFiles() map[string]string {
	return map[string]string{
		"phondata":          "phon",
		"phonindex":         "index",
		"phontab":           "tab",
		"phondata-manifest": "manifest",
		"intonations":       "inton",
		"en_dict":           "dict",
		"en-gb_dict":        "dict-gb",
		"voices/en":         "voice",
	}
}

func TestPhase2RHVoiceLayoutValidator(t *testing.T) {
	langSpec := assetLayoutSpec{Validator: "rhvoice_data", Kind: "language", InstallPath: "languages/Russian"}
	archive := writeRawTarGz(t, phase2RawEntries(rhvoiceLanguageFiles("Russian")))
	ext, err := ExtractAssetArchiveWithLayout(archive, AssetFormatTarGz, t.TempDir(), langSpec)
	requireNoError(t, err, "extract language")
	if err := ValidateAssetTreeLayout(ext.Dir, langSpec); err != nil {
		t.Fatalf("validate language tree: %v", err)
	}

	voiceSpec := assetLayoutSpec{Validator: "rhvoice_data", Kind: "voice", InstallPath: "voices/irina"}
	archive = writeRawTarGz(t, phase2RawEntries(rhvoiceVoiceFiles("Irina", "Russian")))
	ext, err = ExtractAssetArchiveWithLayout(archive, AssetFormatTarGz, t.TempDir(), voiceSpec)
	requireNoError(t, err, "extract voice")
	if err := ValidateAssetTreeLayout(ext.Dir, voiceSpec); err != nil {
		t.Fatalf("validate voice tree: %v", err)
	}

	t.Run("archive rejects missing and forbidden language paths", func(t *testing.T) {
		missing := rhvoiceLanguageFiles("Russian")
		delete(missing, "phrasing.dt")
		_, err := ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(missing)), AssetFormatTarGz, t.TempDir(), langSpec)
		assertExitCode(t, err, configedit.ExitValidation)

		extra := rhvoiceLanguageFiles("Russian")
		extra["voice.info"] = "name=Irina\nlanguage=Russian\nformat=1\n"
		_, err = ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(extra)), AssetFormatTarGz, t.TempDir(), langSpec)
		assertExitCode(t, err, configedit.ExitValidation)

		sample := rhvoiceLanguageFiles("Russian")
		sample["16000/voice.data"] = "samples"
		_, err = ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(sample)), AssetFormatTarGz, t.TempDir(), langSpec)
		assertExitCode(t, err, configedit.ExitValidation)
	})

	t.Run("language content and context negatives", func(t *testing.T) {
		cases := []struct {
			name   string
			spec   assetLayoutSpec
			mutate func(map[string]string)
		}{
			{"missing fst", langSpec, func(f map[string]string) { delete(f, "ru.fst") }},
			{"name mismatch", langSpec, func(f map[string]string) { f["language.info"] = "name=English\nformat=1\n" }},
			{"duplicate key", langSpec, func(f map[string]string) { f["language.info"] = "name=Russian\nformat=1\nformat=1\n" }},
			{"bad format", langSpec, func(f map[string]string) { f["language.info"] = "name=Russian\nformat=x\n" }},
			{"missing context", assetLayoutSpec{Validator: "rhvoice_data"}, func(map[string]string) {}},
			{"not two components", assetLayoutSpec{Validator: "rhvoice_data", Kind: "language", InstallPath: "Russian"}, func(map[string]string) {}},
			{"wrong kind", assetLayoutSpec{Validator: "rhvoice_data", Kind: "voice", InstallPath: "languages/Russian"}, func(map[string]string) {}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				files := rhvoiceLanguageFiles("Russian")
				tc.mutate(files)
				if err := ValidateAssetTreeLayout(phase2WriteTree(t, files), tc.spec); err == nil {
					t.Fatal("negative language tree accepted")
				}
			})
		}
	})

	t.Run("voice content and context negatives", func(t *testing.T) {
		cases := []struct {
			name   string
			spec   assetLayoutSpec
			mutate func(map[string]string)
		}{
			{"missing sample", voiceSpec, func(f map[string]string) { delete(f, "16000/voice.data") }},
			{"missing params", voiceSpec, func(f map[string]string) { delete(f, "voice.params") }},
			{"bad slug", assetLayoutSpec{Validator: "rhvoice_data", Kind: "voice", InstallPath: "voices/Irina"}, func(map[string]string) {}},
			{"name mismatch", voiceSpec, func(f map[string]string) { f["voice.info"] = "name=Eve\nlanguage=Russian\nformat=1\n" }},
			{"missing language", voiceSpec, func(f map[string]string) { f["voice.info"] = "name=Irina\nformat=1\n" }},
			{"bad format", voiceSpec, func(f map[string]string) { f["voice.info"] = "name=Irina\nlanguage=Russian\nformat=bad\n" }},
			{"language info in voice", voiceSpec, func(f map[string]string) { f["language.info"] = "name=Russian\nformat=1\n" }},
			{"root fst in voice", voiceSpec, func(f map[string]string) { f["ru.fst"] = "fst" }},
			{"wrong path prefix", assetLayoutSpec{Validator: "rhvoice_data", Kind: "voice", InstallPath: "languages/irina"}, func(map[string]string) {}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				files := rhvoiceVoiceFiles("Irina", "Russian")
				tc.mutate(files)
				if err := ValidateAssetTreeLayout(phase2WriteTree(t, files), tc.spec); err == nil {
					t.Fatal("negative voice tree accepted")
				}
			})
		}
	})

	t.Run("profile case fold and symlink rejection", func(t *testing.T) {
		files := rhvoiceVoiceFiles("Evgeniy-Rus", "Russian")
		spec := assetLayoutSpec{Validator: "rhvoice_data", Kind: "voice", InstallPath: "voices/evgeniy-rus"}
		if err := ValidateAssetTreeLayout(phase2WriteTree(t, files), spec); err != nil {
			t.Fatalf("profile case fold rejected: %v", err)
		}
		dir := phase2WriteTree(t, rhvoiceVoiceFiles("Irina", "Russian"))
		if err := os.Symlink("voice.params", filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		if err := ValidateAssetTreeLayout(dir, voiceSpec); err == nil {
			t.Fatal("symlink accepted in rhvoice_data tree")
		}
		// Archive symlinks are rejected before tree validation too.
		entries := phase2RawEntries(rhvoiceVoiceFiles("Irina", "Russian"))
		entries = append(entries, rawTarEntry{hdr: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "voice.params"}})
		_, err := ExtractAssetArchiveWithLayout(writeRawTarGz(t, entries), AssetFormatTarGz, t.TempDir(), voiceSpec)
		assertExitCode(t, err, configedit.ExitValidation)
	})
}

func TestPhase2ESpeakDataValidator(t *testing.T) {
	spec := assetLayoutSpec{Validator: "espeak_data", Kind: "data", InstallPath: "espeak-data"}
	archive := writeRawTarGz(t, phase2RawEntries(espeakDataFiles()))
	ext, err := ExtractAssetArchiveWithLayout(archive, AssetFormatTarGz, t.TempDir(), spec)
	requireNoError(t, err, "extract espeak_data")
	if err := ValidateAssetTreeLayout(ext.Dir, spec); err != nil {
		t.Fatalf("validate espeak_data tree: %v", err)
	}

	t.Run("archive required and forbidden paths", func(t *testing.T) {
		missing := espeakDataFiles()
		delete(missing, "phontab")
		_, err := ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(missing)), AssetFormatTarGz, t.TempDir(), spec)
		assertExitCode(t, err, configedit.ExitValidation)

		noVoices := espeakDataFiles()
		delete(noVoices, "voices/en")
		_, err = ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(noVoices)), AssetFormatTarGz, t.TempDir(), spec)
		assertExitCode(t, err, configedit.ExitValidation)

		forbidden := espeakDataFiles()
		forbidden["espeak-ng-data/phondata"] = "ng"
		_, err = ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(forbidden)), AssetFormatTarGz, t.TempDir(), spec)
		assertExitCode(t, err, configedit.ExitValidation)
	})

	t.Run("tree context and structure", func(t *testing.T) {
		cases := []struct {
			name   string
			spec   assetLayoutSpec
			mutate func(map[string]string)
		}{
			{"missing dict", spec, func(f map[string]string) { delete(f, "en_dict") }},
			{"voices without files", spec, func(f map[string]string) { delete(f, "voices/en") }},
			{"wrong kind", assetLayoutSpec{Validator: "espeak_data", Kind: "language", InstallPath: "espeak-data"}, func(map[string]string) {}},
			{"wrong install path", assetLayoutSpec{Validator: "espeak_data", Kind: "data", InstallPath: "data/espeak-data"}, func(map[string]string) {}},
			{"missing context", assetLayoutSpec{Validator: "espeak_data"}, func(map[string]string) {}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				files := espeakDataFiles()
				tc.mutate(files)
				if err := ValidateAssetTreeLayout(phase2WriteTree(t, files), tc.spec); err == nil {
					t.Fatal("negative espeak_data tree accepted")
				}
			})
		}
	})
}

func TestPhase2ESpeakNGDataValidator(t *testing.T) {
	spec := assetLayoutSpec{Validator: "espeak_ng_data", Kind: "data", InstallPath: "espeak-ng-data"}
	archive := writeRawTarGz(t, phase2RawEntries(espeakNGDataFiles()))
	ext, err := ExtractAssetArchiveWithLayout(archive, AssetFormatTarGz, t.TempDir(), spec)
	requireNoError(t, err, "extract espeak_ng_data")
	if err := ValidateAssetTreeLayout(ext.Dir, spec); err != nil {
		t.Fatalf("validate espeak_ng_data tree: %v", err)
	}

	t.Run("archive required and forbidden paths", func(t *testing.T) {
		required := []string{"phondata", "phonindex", "phontab", "phondata-manifest", "intonations"}
		for _, rel := range required {
			t.Run("missing "+rel, func(t *testing.T) {
				files := espeakNGDataFiles()
				delete(files, rel)
				_, err := ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(files)), AssetFormatTarGz, t.TempDir(), spec)
				assertExitCode(t, err, configedit.ExitValidation)
			})
		}

		noDict := espeakNGDataFiles()
		delete(noDict, "en_dict")
		delete(noDict, "en-gb_dict")
		_, err := ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(noDict)), AssetFormatTarGz, t.TempDir(), spec)
		assertExitCode(t, err, configedit.ExitValidation)

		noVoices := espeakNGDataFiles()
		delete(noVoices, "voices/en")
		_, err = ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(noVoices)), AssetFormatTarGz, t.TempDir(), spec)
		assertExitCode(t, err, configedit.ExitValidation)

		for _, forbidden := range []string{"espeak-data/phondata", "espeak-data/voices/en"} {
			files := espeakNGDataFiles()
			files[forbidden] = "nested"
			_, err := ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(files)), AssetFormatTarGz, t.TempDir(), spec)
			assertExitCode(t, err, configedit.ExitValidation)
		}

		traversal := espeakNGDataFiles()
		traversal["../escape"] = "evil"
		_, err = ExtractAssetArchiveWithLayout(writeRawTarGz(t, phase2RawEntries(traversal)), AssetFormatTarGz, t.TempDir(), spec)
		assertExitCode(t, err, configedit.ExitValidation)
	})

	t.Run("install paths", func(t *testing.T) {
		bad := []struct{ name, path string }{
			{"empty", ""},
			{"classic name", "espeak-data"},
			{"nested path", "data/espeak-ng-data"},
			{"traversal", "../espeak-ng-data"},
			{"too deep", "espeak-ng-data/voices"},
			{"absolute", "/espeak-ng-data"},
		}
		for _, tc := range bad {
			t.Run(tc.name, func(t *testing.T) {
				badSpec := assetLayoutSpec{Validator: "espeak_ng_data", Kind: "data", InstallPath: tc.path}
				if err := ValidateAssetTreeLayout(phase2WriteTree(t, espeakNGDataFiles()), badSpec); err == nil {
					t.Fatalf("install_path %q accepted", tc.path)
				}
			})
		}
	})

	t.Run("tree context and structure", func(t *testing.T) {
		cases := []struct {
			name   string
			spec   assetLayoutSpec
			mutate func(map[string]string)
		}{
			{"missing dict", spec, func(f map[string]string) {
				delete(f, "en_dict")
				delete(f, "en-gb_dict")
			}},
			{"voices without files", spec, func(f map[string]string) { delete(f, "voices/en") }},
			{"nested espeak-data dir", spec, func(f map[string]string) { f["espeak-data/en_dict"] = "nested" }},
			{"nested espeak-ng-data dir", spec, func(f map[string]string) { f["espeak-ng-data/en_dict"] = "nested" }},
			{"wrong kind", assetLayoutSpec{Validator: "espeak_ng_data", Kind: "language", InstallPath: "espeak-ng-data"}, func(map[string]string) {}},
			{"missing context", assetLayoutSpec{Validator: "espeak_ng_data"}, func(map[string]string) {}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				files := espeakNGDataFiles()
				tc.mutate(files)
				if err := ValidateAssetTreeLayout(phase2WriteTree(t, files), tc.spec); err == nil {
					t.Fatal("negative espeak_ng_data tree accepted")
				}
			})
		}
	})

	t.Run("manifest allowlist and binding", func(t *testing.T) {
		assets := genericAssetsManifest()
		k := assets.Kinds["voices"]
		k.Binding.Root = BindingRootData
		k.Binding.PathPolicy = PathPolicyComp
		k.Layout = ManifestAssetLayout{
			Validator: "espeak_ng_data",
			Required: []string{
				"phondata", "phonindex", "phontab", "phondata-manifest",
				"intonations", "*_dict", "voices/",
			},
			Forbidden: []string{"espeak-ng-data/", "espeak-data/"},
		}
		assets.Kinds["voices"] = k
		m := &Manifest{
			SchemaVersion: ManifestSchemaVersion, Engine: "custom", PluginVersion: "1.0.0",
			RuntimeConfig: genericSchema(), Runtime: genericRuntime(), Assets: assets,
		}
		if err := validateManifestTestManifest(m); err != nil {
			t.Fatalf("espeak_ng_data manifest rejected: %v", err)
		}
	})
}

func TestPhase2ManifestEngineDataBindingContext(t *testing.T) {
	base := func() *Manifest {
		assets := genericAssetsManifest()
		k := assets.Kinds["voices"]
		k.Binding.Root = BindingRootData
		assets.Kinds["voices"] = k
		runtime := genericRuntime()
		return &Manifest{
			SchemaVersion: ManifestSchemaVersion, Engine: "custom", PluginVersion: "1.0.0",
			RuntimeConfig: genericSchema(), Runtime: runtime, Assets: assets,
		}
	}
	if err := validateManifestTestManifest(base()); err != nil {
		t.Fatalf("engine_data binding with declared requirement rejected: %v", err)
	}
	t.Run("config key mismatch rejected", func(t *testing.T) {
		m := base()
		r := m.Runtime.Requirements[0]
		r.ConfigKey = "voice"
		m.Runtime.Requirements[0] = r
		err := validateManifestTestManifest(m)
		if err == nil || !strings.Contains(err.Error(), "config_key") {
			t.Fatalf("config_key mismatch error = %v", err)
		}
	})
	t.Run("undeclared requirement rejected", func(t *testing.T) {
		m := base()
		k := m.Assets.Kinds["voices"]
		k.Binding.Requirement = "missing"
		m.Assets.Kinds["voices"] = k
		err := validateManifestTestManifest(m)
		if err == nil || !strings.Contains(err.Error(), "not declared in runtime.requirements") {
			t.Fatalf("undeclared requirement error = %v", err)
		}
	})
	t.Run("catalog provider schema2 only", func(t *testing.T) {
		m := base()
		r := m.Runtime.Requirements[0]
		r.ProvidedBy = []string{"catalog"}
		m.Runtime.Requirements[0] = r
		if err := validateManifestTestManifest(m); err != nil {
			t.Fatalf("schema2 catalog provider rejected: %v", err)
		}
		m1 := base()
		m1.SchemaVersion = ManifestSchemaVersionV1
		m1.RuntimeConfig = nil
		m1.Assets = nil
		m1.Runtime = genericRuntime()
		r = m1.Runtime.Requirements[0]
		r.ProvidedBy = []string{"catalog"}
		m1.Runtime.Requirements[0] = r
		if err := validateManifestTestManifest(m1); err == nil {
			t.Fatal("schema1 catalog provider accepted")
		}
	})
	t.Run("data requirement kind accepted in schema2", func(t *testing.T) {
		m := base()
		r := m.Runtime.Requirements[0]
		r.Kind = "data"
		m.Runtime.Requirements[0] = r
		if err := validateManifestTestManifest(m); err != nil {
			t.Fatalf("schema2 data requirement rejected: %v", err)
		}
	})
	t.Run("data requirement kind requires schema2", func(t *testing.T) {
		m1 := base()
		m1.SchemaVersion = ManifestSchemaVersionV1
		m1.RuntimeConfig = nil
		m1.Assets = nil
		r := m1.Runtime.Requirements[0]
		r.Kind = "data"
		m1.Runtime.Requirements[0] = r
		err := validateManifestTestManifest(m1)
		if err == nil || !strings.Contains(err.Error(), "requires schema_version 2") {
			t.Fatalf("schema1 data requirement error = %v", err)
		}
	})
}

func TestPhase2CatalogProviderPreflight(t *testing.T) {
	req := Requirement{
		ID: "rhvoice_data", Kind: "voice_data", ConfigKey: "data_path",
		ProvidedBy: []string{"catalog"},
	}
	manifest := &Manifest{Runtime: &ManifestRuntime{Requirements: []Requirement{req}}}
	ctx := t.Context()
	_ = ctx

	t.Run("descriptor alone does not satisfy", func(t *testing.T) {
		_, err := PreflightRequirementsWithOptions(manifest, "", nil, os.Getenv, PreflightOptions{})
		if err == nil {
			t.Fatal("catalog requirement satisfied without provider")
		}
	})
	t.Run("planned provider satisfies with final config", func(t *testing.T) {
		finalRoot := filepath.Join(t.TempDir(), "engine-data")
		cfg := []byte("data_path = \"" + finalRoot + "\"\n")
		rep, err := PreflightRequirementsWithOptions(manifest, "", cfg, os.Getenv, PreflightOptions{
			CatalogProviders: map[string]PreflightCatalogProvider{
				"rhvoice_data": {Requirement: "rhvoice_data", Root: finalRoot, AssetIDs: []string{"lang"}, Planned: true},
			},
		})
		requireNoError(t, err, "planned provider preflight")
		if len(rep.Requirements) != 1 || !rep.Requirements[0].Satisfied || rep.Requirements[0].Detail != "planned catalog asset" {
			t.Fatalf("preflight report = %+v", rep)
		}
	})
	t.Run("staged provider requires real staged root", func(t *testing.T) {
		finalRoot := filepath.Join(t.TempDir(), "final")
		cfg := []byte("data_path = \"" + finalRoot + "\"\n")
		opts := PreflightOptions{CatalogProviders: map[string]PreflightCatalogProvider{
			"rhvoice_data": {Requirement: "rhvoice_data", Root: filepath.Join(t.TempDir(), "missing"), AssetIDs: []string{"lang"}, Staged: true},
		}}
		// The overlay config must point at the staged root; test both a
		// mismatched config conflict and the missing staged directory.
		if _, err := PreflightRequirementsWithOptions(manifest, "", cfg, os.Getenv, opts); err == nil || !strings.Contains(err.Error(), "binding conflict") {
			t.Fatalf("staged config conflict error = %v", err)
		}
		stagedRoot := filepath.Join(t.TempDir(), "staged")
		cfgStaged := []byte("data_path = \"" + stagedRoot + "\"\n")
		opts.CatalogProviders["rhvoice_data"] = PreflightCatalogProvider{Requirement: "rhvoice_data", Root: stagedRoot, AssetIDs: []string{"lang"}, Staged: true}
		if _, err := PreflightRequirementsWithOptions(manifest, "", cfgStaged, os.Getenv, opts); err == nil {
			t.Fatal("missing staged root satisfied")
		}
		requireNoError(t, os.MkdirAll(stagedRoot, 0o700), "mkdir staged")
		rep, err := PreflightRequirementsWithOptions(manifest, "", cfgStaged, os.Getenv, opts)
		requireNoError(t, err, "staged provider preflight")
		if rep.Requirements[0].Detail != "staged catalog asset" {
			t.Fatalf("staged detail = %q", rep.Requirements[0].Detail)
		}
	})
	t.Run("invalid provider shape rejected", func(t *testing.T) {
		_, err := PreflightRequirementsWithOptions(manifest, "", nil, os.Getenv, PreflightOptions{
			CatalogProviders: map[string]PreflightCatalogProvider{
				"rhvoice_data": {Requirement: "other", Root: "/tmp", AssetIDs: []string{"a"}},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("mismatched provider requirement error = %v", err)
		}
		_, err = PreflightRequirementsWithOptions(manifest, "", nil, os.Getenv, PreflightOptions{
			CatalogProviders: map[string]PreflightCatalogProvider{
				"rhvoice_data": {Requirement: "rhvoice_data", Root: "/tmp"},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "no selected or installed asset ids") {
			t.Fatalf("empty ids error = %v", err)
		}
	})
	t.Run("empty path system voice_data defers", func(t *testing.T) {
		reqs := []Requirement{
			{ID: "espeak_data", Kind: "voice_data", ConfigKey: "voice_data_path", ProvidedBy: []string{"system", "catalog"}},
			{ID: "data", Kind: "data_dir", ConfigKey: "data_path", ProvidedBy: []string{"system", "catalog"}},
			{ID: "models", Kind: "model_dir", ConfigKey: "model_path", ProvidedBy: []string{"system"}},
		}
		m := &Manifest{Runtime: &ManifestRuntime{Requirements: reqs}}
		rep, err := PreflightRequirementsWithOptions(m, "", nil, os.Getenv, PreflightOptions{})
		if err != nil {
			// model_dir is intentionally not deferred, proving the narrow rule.
			if !strings.Contains(err.Error(), "models") {
				t.Fatalf("unexpected G11 error: %v", err)
			}
		} else {
			t.Fatal("model_dir requirement unexpectedly satisfied")
		}
		for _, r := range rep.Requirements {
			switch r.ID {
			case "espeak_data", "data":
				if !r.Satisfied || !strings.Contains(r.Detail, "deferred") {
					t.Fatalf("requirement %s not deferred: %+v", r.ID, r)
				}
			case "models":
				if r.Satisfied {
					t.Fatal("model_dir satisfied by G11 deferral")
				}
			}
		}
		// An explicit non-existent path must still fail early.
		explicit := []byte("voice_data_path = \"/definitely/not/present/voicego-data\"\n")
		_, err = PreflightRequirementsWithOptions(&Manifest{Runtime: &ManifestRuntime{Requirements: []Requirement{reqs[0]}}}, "", explicit, os.Getenv, PreflightOptions{})
		if err == nil {
			t.Fatal("explicit missing voice_data_path deferred")
		}
	})
}

var _ = enginehost.PluginConfigSchema{}

func phase2GenericManifest() *Manifest {
	return &Manifest{
		SchemaVersion: ManifestSchemaVersion, Engine: "custom", PluginVersion: "1.0.0",
		DisplayName: "Custom", RuntimeConfig: genericSchema(),
		Runtime: genericRuntime(), Assets: genericAssetsManifest(),
	}
}

type phase2CountingTransport struct {
	base   http.RoundTripper
	mu     sync.Mutex
	counts map[string]int
}

func (c *phase2CountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	if c.counts == nil {
		c.counts = map[string]int{}
	}
	c.counts[req.URL.Path]++
	c.mu.Unlock()
	base := c.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func (c *phase2CountingTransport) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[path]
}

func TestPhase2FreshInstallStagingAndConformance(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	tr := &phase2CountingTransport{}
	mgr := w.manager(func(o *Options) { o.HTTPClient = &http.Client{Transport: tr} })
	ctx := t.Context()
	manifest := phase2GenericManifest()
	template := []byte("voice = \"en\"\n")
	finalRoot := e.paths.EngineDataDir("custom")
	finalCfgPath := e.paths.EngineConfigPath("custom")

	stage, err := prepareFreshInstallAssets(ctx, mgr, "custom", manifest, "1.0.0", template, template, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
	})
	requireNoError(t, err, "stage selected asset")
	stagedRoot := stage.Providers["voices"].Root
	p := stage.Providers["voices"]
	if !p.Staged || len(p.AssetIDs) != 1 || p.AssetIDs[0] != "voice-small" {
		t.Fatalf("staged provider = %+v", p)
	}
	if stagedRoot == "" || stagedRoot == finalRoot || strings.HasPrefix(stagedRoot, finalRoot) {
		t.Fatalf("staged root %q should be a private temp dir, not final root %q", stagedRoot, finalRoot)
	}
	if !pathExists(filepath.Join(stagedRoot, "voice-small", "model.bin")) {
		t.Fatalf("staged asset tree missing under %s", stagedRoot)
	}
	overlay := decodeConfigMap(stage.OverlayConfig)
	if overlay["data_path"] != stagedRoot {
		t.Fatalf("overlay data_path = %v, want staged root %s (config %s)", overlay["data_path"], stagedRoot, stage.OverlayConfig)
	}
	if u, _ := os.Stat(stagedRoot); u == nil || u.Mode().Perm()&0o077 != 0 {
		t.Fatalf("staged root mode = %v", u)
	}
	if pathExists(finalCfgPath) {
		t.Fatal("staging wrote persistent runtime config")
	}
	if pathExists(filepath.Join(finalRoot, "voice-small")) {
		t.Fatal("staging wrote final asset tree")
	}
	// The staged config is usable for real conformance checks.
	bin := filepath.Join(t.TempDir(), "voicego-engine-custom")
	requireNoError(t, os.WriteFile(bin, readFakeEngineBytes(t), 0o755), "write fake engine")
	if err := RunConformance(ctx, bin, "custom", stage.OverlayConfig, 30*time.Second, false); err != nil {
		t.Fatalf("staged conformance failed: %v", err)
	}
	stage.Cleanup()
	if pathExists(stagedRoot) {
		t.Fatalf("stage cleanup left %s", stagedRoot)
	}

	if got := tr.count("/voice-small-1.0.0.tar.gz"); got != 1 {
		t.Fatalf("archive fetches after staging = %d, want 1", got)
	}
}

func TestPhase2FreshInstallBindingConflictBeforeDownload(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	tr := &phase2CountingTransport{}
	mgr := w.manager(func(o *Options) { o.HTTPClient = &http.Client{Transport: tr} })
	ctx := t.Context()
	manifest := phase2GenericManifest()
	template := []byte("voice = \"en\"\n")
	finalRoot := e.paths.EngineDataDir("custom")
	cfgPath := e.paths.EngineConfigPath("custom")
	mismatch := []byte("voice = \"en\"\ndata_path = \"/explicit/mismatch\"\n")
	requireNoError(t, os.WriteFile(cfgPath, mismatch, 0o600), "write mismatch config")
	_, err := prepareFreshInstallAssets(ctx, mgr, "custom", manifest, "1.0.0", template, mismatch, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
	})
	if err == nil || !strings.Contains(err.Error(), "binding conflict") {
		t.Fatalf("mismatched explicit config error = %v", err)
	}
	if got := tr.count("/voice-small-1.0.0.tar.gz"); got != 0 {
		t.Fatalf("binding conflict downloaded archive %d times", got)
	}
	if !pathExists(cfgPath) {
		t.Fatal("conflict removed existing config")
	}

	// An explicit config equal to the final binding root is accepted, staged
	// under the temp root only in the overlay, and leaves config untouched.
	accepted := []byte("voice = \"en\"\ndata_path = \"" + finalRoot + "\"\n")
	requireNoError(t, os.WriteFile(cfgPath, accepted, 0o600), "write accepted config")
	stage, err := prepareFreshInstallAssets(ctx, mgr, "custom", manifest, "1.0.0", template, accepted, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
	})
	requireNoError(t, err, "equal explicit config staging")
	defer stage.Cleanup()
	stagedRoot := stage.Providers["voices"].Root
	overlay := decodeConfigMap(stage.OverlayConfig)
	if overlay["data_path"] != stagedRoot {
		t.Fatalf("overlay data_path = %v, want staged %s", overlay["data_path"], stagedRoot)
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != string(accepted) {
		t.Fatalf("staging modified explicit config: %q", got)
	}
	if got := tr.count("/voice-small-1.0.0.tar.gz"); got != 1 {
		t.Fatalf("equal config archive fetches = %d, want 1", got)
	}
}

func TestPhase2FreshInstallSingleDownloadAndSeeds(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	tr := &phase2CountingTransport{}
	mgr := w.manager(func(o *Options) {
		o.HTTPClient = &http.Client{Transport: tr}
	})
	ctx := t.Context()
	res, err := mgr.Install(ctx, InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"},
		AssetOptions: map[string]string{"model_tag": "large", "enable": "true"}, Yes: true,
	})
	requireNoError(t, err, "fresh install with asset")
	if !res.Changed || len(res.Assets) != 1 || res.Assets[0].Action != "install" || !res.Assets[0].Installed {
		t.Fatalf("fresh install result = %+v", res)
	}
	if got := tr.count("/voice-small-1.0.0.tar.gz"); got != 1 {
		t.Fatalf("fresh install archive fetches = %d, want 1 (staging cache must be reused)", got)
	}
	finalRoot := e.paths.EngineDataDir("custom")
	cfg, err := os.ReadFile(e.paths.EngineConfigPath("custom"))
	requireNoError(t, err, "read seeded config")
	cfgDoc := decodeConfigMap(cfg)
	if cfgDoc["data_path"] != finalRoot || cfgDoc["custom_model"] != "large" || cfgDoc["custom_enabled"] != true {
		t.Fatalf("fresh install config = %q (%+v)", cfg, cfgDoc)
	}
	assetPath := filepath.Join(finalRoot, "voice-small")
	if got, err := os.ReadFile(filepath.Join(assetPath, "model.bin")); err != nil || string(got) != "model-1.0.0" {
		t.Fatalf("final asset tree = %q, %v", got, err)
	}
	ledger, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load asset ledger")
	entry := ledger.Assets["voice-small"]
	if entry == nil || len(entry.Seeded) != 3 || entry.Seeded[2].RuntimeKey != "data_path" || entry.Seeded[2].Value != finalRoot {
		t.Fatalf("fresh install asset ledger entry = %+v", entry)
	}
	ver, err := VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify fresh install asset")
	if !ver.OK || len(ver.Assets) != 1 || !ver.Assets[0].OK || ver.Assets[0].Path != assetPath {
		t.Fatalf("verify fresh install = %+v", ver)
	}
}

func TestPhase2FreshInstallDryRunNoStagingOrDownload(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	tr := &phase2CountingTransport{}
	mgr := w.manager(func(o *Options) { o.HTTPClient = &http.Client{Transport: tr} })
	ctx := t.Context()
	res, err := mgr.Install(ctx, InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, DryRun: true, Yes: true,
	})
	requireNoError(t, err, "dry-run fresh install")
	if !res.DryRun || res.Plan == nil {
		t.Fatalf("dry-run result = %+v", res)
	}
	if len(res.Plan.Assets) != 1 || res.Plan.Assets[0].Action != "install" {
		t.Fatalf("dry-run plan assets = %+v", res.Plan.Assets)
	}
	if !res.Plan.ConformanceDeferred || strings.TrimSpace(res.Plan.ConformanceMessage) == "" {
		t.Fatalf("dry-run conformance deferral = %+v", res.Plan)
	}
	if got := tr.count("/voice-small-1.0.0.tar.gz"); got != 0 {
		t.Fatalf("dry-run downloaded archive %d times", got)
	}
	if pathExists(e.paths.EngineConfigPath("custom")) || pathExists(e.ledgerPath("custom")) ||
		pathExists(e.versionDir("custom", "1.0.0")) {
		t.Fatal("dry-run fresh install wrote state")
	}
	entries, _ := os.ReadDir(e.paths.DownloadsDir())
	if len(entries) != 0 {
		t.Fatalf("dry-run populated download cache: %v", entries)
	}
}

func TestPhase2FreshInstallConformanceFailureRollback(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", nil)
	e := w.e
	tr := &phase2CountingTransport{}
	mgr := w.manager(func(o *Options) {
		o.NoCheck = false
		o.ConformanceTimeout = 5 * time.Second
		o.HTTPClient = &http.Client{Transport: tr}
	})
	_, err := mgr.Install(t.Context(), InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, Yes: true,
	})
	assertExitCode(t, err, 4)
	if got := tr.count("/voice-small-1.0.0.tar.gz"); got != 1 {
		t.Fatalf("failed conformance archive fetches = %d, want 1", got)
	}
	finalRoot := e.paths.EngineDataDir("custom")
	if pathExists(filepath.Join(finalRoot, "voice-small")) {
		t.Fatal("failed conformance left final asset tree")
	}
	if pathExists(e.versionDir("custom", "1.0.0")) || pathExists(e.symlink("custom")) ||
		pathExists(e.ledgerPath("custom")) || pathExists(e.dropIn("custom")) ||
		pathExists(e.paths.EngineConfigPath("custom")) {
		t.Fatal("failed conformance left plugin or config state")
	}
	if pending, _ := JournalStatus(e.paths); pending {
		t.Fatal("failed conformance left pending journal")
	}
	if entries, _ := os.ReadDir(filepath.Join(e.pluginsRoot(), ".staging")); len(entries) != 0 {
		t.Fatalf("failed conformance left plugin staging: %v", entries)
	}
}

func TestPhase2NoAssetsMatrix(t *testing.T) {
	t.Run("selection options rejected", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{
			Engine: "custom", Version: "1.0.0", Sign: true,
			Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
		})
		mgr := catalogMgr(e, "")
		_, err := mgr.Install(t.Context(), InstallRequest{File: bundle, NoAssets: true, Assets: []string{"voice-small"}})
		if err == nil {
			t.Fatal("--no-assets with --asset accepted")
		}
		assertExitCode(t, err, configedit.ExitUsage)
	})

	t.Run("system empty path deletion deferred", func(t *testing.T) {
		e := newTestEnv(t)
		bundle, _ := e.bundle(bundleSpec{
			Engine: "custom", Version: "1.0.0", Sign: true,
			Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: genericRuntime(),
		})
		mgr := catalogMgr(e, "")
		res, err := mgr.Install(t.Context(), InstallRequest{File: bundle, NoAssets: true})
		requireNoError(t, err, "no-assets system deferral")
		if res.Requirements == nil || len(res.Requirements.Requirements) != 1 ||
			!res.Requirements.Requirements[0].Satisfied ||
			!strings.Contains(res.Requirements.Requirements[0].Detail, "deferred") {
			t.Fatalf("deferral report = %+v", res.Requirements)
		}
		if pathExists(e.paths.EngineDataDir("custom") + "/voice-small") {
			t.Fatal("no-assets installed recommended catalog data")
		}
	})

	t.Run("catalog only requirement fails without asset state", func(t *testing.T) {
		e, mgr, _, _ := phase2CatalogOnlyWorld(t, nil)
		_, err := mgr.Install(t.Context(), InstallRequest{Name: "custom", Version: "1.0.0"})
		if err == nil {
			t.Fatal("catalog-only requirement installed without assets")
		}
		if !strings.Contains(err.Error(), "not satisfied") {
			t.Fatalf("catalog-only no-assets error = %v", err)
		}
		if pathExists(e.ledgerPath("custom")) || pathExists(e.symlink("custom")) ||
			pathExists(e.versionDir("custom", "1.0.0")) || pathExists(e.paths.EngineConfigPath("custom")) {
			t.Fatal("failed catalog-only install left plugin state")
		}
	})
}

func phase2CatalogOnlyWorld(t *testing.T, mutate func(*CatalogAssetDescriptor)) (*testEnv, *Manager, string, string) {
	t.Helper()
	e := newTestEnv(t)
	runtime := &ManifestRuntime{Requirements: []Requirement{{
		ID: "voices", Kind: "data_dir", ConfigKey: "data_path", ProvidedBy: []string{"catalog"},
	}}}
	bundle, _ := e.bundle(bundleSpec{
		Engine: "custom", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\n", Schema: genericSchema(), Assets: genericAssetsManifest(), Runtime: runtime,
	})
	dir := filepath.Join(e.parent, "assets")
	requireNoError(t, os.MkdirAll(dir, 0o700), "mkdir assets")
	index, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{{
		id: "voice-small", version: "1.0.0", content: "model-v1", mutate: mutate,
	}})
	mgr := catalogMgr(e, index, func(o *Options) { o.Host = genericTestHost() })
	return e, mgr, bundle, dir
}

func TestPhase2CatalogOnlyFreshInstallAndLastProviderForce(t *testing.T) {
	e, mgr, _, _ := phase2CatalogOnlyWorld(t, nil)
	ctx := t.Context()
	res, err := mgr.Install(ctx, InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, Yes: true,
	})
	requireNoError(t, err, "catalog-only explicit asset fresh install")
	if len(res.Assets) != 1 || res.Assets[0].Action != "install" || res.Assets[0].Installed != true {
		t.Fatalf("fresh catalog-only asset result = %+v", res)
	}
	cfgPath := e.paths.EngineConfigPath("custom")
	cfgBefore, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read final config")
	finalRoot := e.paths.EngineDataDir("custom")
	if decodeConfigMap(cfgBefore)["data_path"] != finalRoot {
		t.Fatalf("final config = %q", cfgBefore)
	}
	assetPath := filepath.Join(finalRoot, "voice-small")
	if !pathExists(filepath.Join(assetPath, "model.bin")) {
		t.Fatal("catalog-only asset tree missing after install")
	}
	_, err = RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}})
	if err == nil {
		t.Fatal("remove of last catalog provider succeeded without force")
	}
	assertExitCode(t, err, configedit.ExitConflict)
	if !strings.Contains(err.Error(), "last healthy catalog provider") {
		t.Fatalf("last-provider error = %v", err)
	}
	if !pathExists(assetPath) || !pathExists(AssetLedgerPath(e.paths, "custom")) {
		t.Fatal("blocked last-provider remove changed state")
	}
	rm, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true})
	requireNoError(t, err, "forced last-provider remove")
	if !strings.Contains(strings.Join(rm.Warnings, "\n"), "last healthy catalog provider") && !strings.Contains(rm.Assets[0].Warnings[0], "last healthy catalog provider") {
		t.Fatalf("forced last-provider warnings = %+v / %+v", rm.Warnings, rm.Assets)
	}
	if pathExists(assetPath) {
		t.Fatal("forced last-provider remove left tree")
	}
	cfgAfter, _ := os.ReadFile(cfgPath)
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatal("last-provider remove edited runtime config")
	}
}

func TestPhase2VerifyStructuredAndConfigWarning(t *testing.T) {
	e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
	ctx := t.Context()
	cfgPath := e.paths.EngineConfigPath("custom")
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}}); err != nil {
		t.Fatalf("install: %v", err)
	}
	ver, err := VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify valid")
	if !ver.OK || len(ver.Assets) != 1 {
		t.Fatalf("verify valid = %+v", ver)
	}
	v := ver.Assets[0]
	if v.ID != "voice-small" || v.Kind != "voices" || v.Path != assetPath || v.State != "ok" || !v.OK ||
		len(v.TreeDigest) != 64 || v.Files < 2 || v.Bytes <= 0 || v.Message != "" {
		t.Fatalf("structured verify view = %+v", v)
	}

	// Explicit config pointing away from the binding root is a non-fatal
	// warning: the tree itself remains valid.
	away := []byte("voice = \"en\"\ndata_path = \"/tmp\"\n")
	requireNoError(t, os.WriteFile(cfgPath, away, 0o600), "write away config")
	ver, err = VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify away config")
	if !ver.OK || len(ver.Assets) != 1 || !ver.Assets[0].OK || ver.Assets[0].State != "ok" {
		t.Fatalf("verify away config = %+v", ver)
	}
	if len(ver.Warnings) == 0 || len(ver.Assets[0].Warnings) == 0 || !strings.Contains(strings.Join(ver.Warnings, "\n"), "points away") {
		t.Fatalf("verify away warnings = %+v / %+v", ver.Warnings, ver.Assets[0].Warnings)
	}

	// Missing tree reports structured missing state and flips overall OK.
	requireNoError(t, os.RemoveAll(assetPath), "remove asset tree")
	ver, err = VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify missing")
	if ver.OK || len(ver.Assets) != 1 || ver.Assets[0].OK || ver.Assets[0].State != AssetStateMissing || ver.Assets[0].Message == "" {
		t.Fatalf("verify missing = %+v", ver)
	}

	// Incomplete/unmanaged tree is not reported healthy.
	requireNoError(t, os.MkdirAll(assetPath, 0o700), "mkdir incomplete")
	requireNoError(t, os.WriteFile(filepath.Join(assetPath, "model.bin"), []byte("model-v1"), 0o644), "incomplete file")
	ver, err = VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify incomplete")
	if ver.OK || len(ver.Assets) != 1 || ver.Assets[0].OK || ver.Assets[0].Message == "" {
		t.Fatalf("verify incomplete = %+v", ver)
	}

	// Unknown asset id is a validation error.
	_, err = VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom", Assets: []string{"absent"}})
	if err == nil {
		t.Fatal("verify unknown asset succeeded")
	}
	assertExitCode(t, err, configedit.ExitValidation)
}

func phase2ResetLedgerSeeds(t *testing.T, e *testEnv, id string, seeded []AssetSeedRecord) {
	t.Helper()
	ledger, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load ledger")
	entry := ledger.Assets[id]
	entry.Seeded = seeded
	requireNoError(t, os.Remove(filepath.Join(entry.Path, ".voicego-asset.json")), "remove asset marker")
	requireNoError(t, writeAssetMarker(entry.Path, "custom", entry), "rewrite asset marker")
	requireNoError(t, SaveAssetLedger(e.paths, ledger), "save asset ledger")
}

func phase2AllRemoveWarnings(res *AssetResult) string {
	var all []string
	all = append(all, res.Warnings...)
	for _, a := range res.Assets {
		all = append(all, a.Warnings...)
	}
	return strings.Join(all, "\n")
}

func TestPhase2RemoveSeedRuleAndAncestorGuards(t *testing.T) {
	t.Run("manifest seed rule current config conflict", func(t *testing.T) {
		e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
		ctx := t.Context()
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}}); err != nil {
			t.Fatalf("install: %v", err)
		}
		// Leave only the manifest seed rule provenance; data_path is removed so
		// the guard can only come from custom_model still matching the rule.
		phase2ResetLedgerSeeds(t, e, "voice-small", []AssetSeedRecord{{RuntimeKey: "custom_model", Value: "small"}})
		cfgPath := e.paths.EngineConfigPath("custom")
		cfgBefore, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read config")
		assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
		_, err = RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}})
		if err == nil {
			t.Fatal("remove ignored manifest seed rule in current config")
		}
		assertExitCode(t, err, configedit.ExitConflict)
		if !strings.Contains(err.Error(), "still set to small") {
			t.Fatalf("seed-rule conflict error = %v", err)
		}
		if !pathExists(assetPath) {
			t.Fatal("seed-rule conflict removed tree")
		}
		rm, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}, Force: true})
		requireNoError(t, err, "forced seed-rule remove")
		if !strings.Contains(phase2AllRemoveWarnings(rm), "still set to small") {
			t.Fatalf("forced seed-rule warnings = %+v / %+v", rm.Warnings, rm.Assets)
		}
		cfgAfter, _ := os.ReadFile(cfgPath)
		if string(cfgAfter) != string(cfgBefore) {
			t.Fatal("seed-rule remove edited runtime config")
		}
	})

	t.Run("ancestor seeded path conflicts on explicit remove", func(t *testing.T) {
		e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
		ctx := t.Context()
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}}); err != nil {
			t.Fatalf("install: %v", err)
		}
		root := e.paths.EngineDataDir("custom")
		phase2ResetLedgerSeeds(t, e, "voice-small", []AssetSeedRecord{{RuntimeKey: "custom_model", Value: root}})
		_, err := RemoveAssets(ctx, mgr, AssetRemoveRequest{Engine: "custom", Assets: []string{"voice-small"}})
		if err == nil {
			t.Fatal("remove ignored ancestor seeded path")
		}
		assertExitCode(t, err, configedit.ExitConflict)
		if !strings.Contains(err.Error(), "contains the removed asset") {
			t.Fatalf("ancestor conflict error = %v", err)
		}
		if !pathExists(filepath.Join(root, "voice-small")) {
			t.Fatal("ancestor conflict removed asset")
		}
	})
}

func TestPhase2VerifyPersistedArtifactLayoutPin(t *testing.T) {
	w := newGenericAssetWorld(t, "1.0.0", "voice-small", "1.0.0", func(d *CatalogAssetDescriptor) {
		d.Artifacts[0].Layout = json.RawMessage(`{"validator":"generic_tree","required":["model.bin"]}`)
	})
	e := w.e
	mgr := w.manager()
	ctx := t.Context()
	if _, err := mgr.Install(ctx, InstallRequest{
		Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, Yes: true,
	}); err != nil {
		t.Fatalf("fresh install with layout pin: %v", err)
	}
	ledger, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load asset ledger")
	entry := ledger.Assets["voice-small"]
	if entry == nil {
		t.Fatal("asset ledger entry missing")
	}
	var pin ManifestAssetLayout
	requireNoError(t, json.Unmarshal(entry.Artifact.Layout, &pin), "decode persisted layout pin")
	if pin.Validator != "generic_tree" || len(pin.Required) != 1 || pin.Required[0] != "model.bin" {
		t.Fatalf("persisted layout pin = %+v (raw %s)", pin, entry.Artifact.Layout)
	}
	ver, err := VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify pinned asset")
	if !ver.OK || len(ver.Assets) != 1 || !ver.Assets[0].OK {
		t.Fatalf("initial verify = %+v", ver)
	}

	assetPath := entry.Path
	requireNoError(t, os.Remove(filepath.Join(assetPath, "model.bin")), "remove pinned required file")
	digest, files, size, derr := computeAssetTreeDigest(assetPath)
	requireNoError(t, derr, "recompute tree digest")
	entry.TreeDigest, entry.Files, entry.Bytes = digest, files, size
	markerPath := filepath.Join(assetPath, AssetMarkerName)
	requireNoError(t, os.Remove(markerPath), "remove marker")
	requireNoError(t, writeAssetMarker(assetPath, "custom", entry), "rewrite marker")
	requireNoError(t, SaveAssetLedger(e.paths, ledger), "save updated asset ledger")
	ver, err = VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify tree missing pinned required pattern")
	if ver.OK || len(ver.Assets) != 1 || ver.Assets[0].OK || ver.Assets[0].State != AssetStateModified ||
		!strings.Contains(ver.Assets[0].Message, "model.bin") {
		t.Fatalf("verify with missing pinned pattern = %+v", ver)
	}

	// Legacy ledger entries have no additive layout pin and fall back to the
	// manifest layout during verification.
	entry.Artifact.Layout = nil
	requireNoError(t, os.Remove(markerPath), "remove marker for legacy entry")
	requireNoError(t, writeAssetMarker(assetPath, "custom", entry), "rewrite legacy marker")
	requireNoError(t, SaveAssetLedger(e.paths, ledger), "save legacy asset ledger")
	ver, err = VerifyAssets(ctx, mgr, AssetVerifyRequest{Engine: "custom"})
	requireNoError(t, err, "verify legacy entry without layout pin")
	if !ver.OK || len(ver.Assets) != 1 || !ver.Assets[0].OK {
		t.Fatalf("verify legacy entry = %+v", ver)
	}
}

func TestPhase2PurgeSeedAndProviderGuards(t *testing.T) {
	t.Run("manifest seed rule current config conflict", func(t *testing.T) {
		e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
		ctx := t.Context()
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}}); err != nil {
			t.Fatalf("install: %v", err)
		}
		phase2ResetLedgerSeeds(t, e, "voice-small", []AssetSeedRecord{{RuntimeKey: "custom_model", Value: "small"}})
		cfgPath := e.paths.EngineConfigPath("custom")
		cfgBefore, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read config")
		assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")

		_, err = mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true})
		if err == nil {
			t.Fatal("purge ignored manifest seed rule in current config")
		}
		assertExitCode(t, err, configedit.ExitConflict)
		if !strings.Contains(err.Error(), "still set to small") {
			t.Fatalf("purge seed-rule conflict = %v", err)
		}
		if !pathExists(assetPath) || !pathExists(AssetLedgerPath(e.paths, "custom")) || !pathExists(e.ledgerPath("custom")) {
			t.Fatal("blocked purge changed plugin or asset state")
		}
		cfgAfter, _ := os.ReadFile(cfgPath)
		if string(cfgAfter) != string(cfgBefore) {
			t.Fatal("blocked purge edited runtime config")
		}

		res, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true, Force: true})
		requireNoError(t, err, "forced purge with seed rule")
		if !strings.Contains(strings.Join(res.Warnings, "\n"), "still set to small") {
			t.Fatalf("forced purge warnings = %+v", res.Warnings)
		}
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) ||
			pathExists(e.ledgerPath("custom")) || pathExists(e.symlink("custom")) {
			t.Fatal("forced purge left plugin or asset state")
		}
		cfgAfter, _ = os.ReadFile(cfgPath)
		if string(cfgAfter) != string(cfgBefore) {
			t.Fatal("forced purge edited runtime config")
		}
	})

	t.Run("ancestor seeded path conflict", func(t *testing.T) {
		e, mgr, _, _ := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
		ctx := t.Context()
		if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"voice-small"}}); err != nil {
			t.Fatalf("install: %v", err)
		}
		root := e.paths.EngineDataDir("custom")
		cfgPath := e.paths.EngineConfigPath("custom")
		cfgData := []byte("voice = \"en\"\ndata_path = \"" + root + "\"\n")
		requireNoError(t, os.WriteFile(cfgPath, cfgData, 0o600), "write isolated config")
		phase2ResetLedgerSeeds(t, e, "voice-small", []AssetSeedRecord{{RuntimeKey: "data_path", Value: root}})
		assetPath := filepath.Join(root, "voice-small")

		_, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true})
		if err == nil {
			t.Fatal("purge ignored ancestor seeded path")
		}
		assertExitCode(t, err, configedit.ExitConflict)
		if !strings.Contains(err.Error(), "contains the removed asset") {
			t.Fatalf("purge ancestor conflict = %v", err)
		}
		if !pathExists(assetPath) || !pathExists(AssetLedgerPath(e.paths, "custom")) {
			t.Fatal("blocked purge removed asset state")
		}
		cfgAfter, _ := os.ReadFile(cfgPath)
		if string(cfgAfter) != string(cfgData) {
			t.Fatal("blocked purge edited runtime config")
		}

		res, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true, Force: true})
		requireNoError(t, err, "forced ancestor purge")
		if !strings.Contains(strings.Join(res.Warnings, "\n"), "contains the removed asset") {
			t.Fatalf("forced ancestor purge warnings = %+v", res.Warnings)
		}
		if pathExists(assetPath) || pathExists(e.ledgerPath("custom")) {
			t.Fatal("forced ancestor purge left plugin or asset state")
		}
		cfgAfter, _ = os.ReadFile(cfgPath)
		if string(cfgAfter) != string(cfgData) {
			t.Fatal("forced ancestor purge edited runtime config")
		}
	})

	t.Run("last catalog provider requires force", func(t *testing.T) {
		e, mgr, _, _ := phase2CatalogOnlyWorld(t, nil)
		ctx := t.Context()
		if _, err := mgr.Install(ctx, InstallRequest{
			Name: "custom", Version: "1.0.0", Assets: []string{"voice-small"}, Yes: true,
		}); err != nil {
			t.Fatalf("fresh catalog-only install: %v", err)
		}
		cfgPath := e.paths.EngineConfigPath("custom")
		cfgBefore, err := os.ReadFile(cfgPath)
		requireNoError(t, err, "read config")
		assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")

		_, err = mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true})
		if err == nil {
			t.Fatal("purge removed last catalog provider without force")
		}
		assertExitCode(t, err, configedit.ExitConflict)
		if !strings.Contains(err.Error(), "last healthy catalog provider") {
			t.Fatalf("purge last-provider conflict = %v", err)
		}
		if !pathExists(assetPath) || !pathExists(AssetLedgerPath(e.paths, "custom")) || !pathExists(e.ledgerPath("custom")) {
			t.Fatal("blocked last-provider purge changed state")
		}
		cfgAfter, _ := os.ReadFile(cfgPath)
		if string(cfgAfter) != string(cfgBefore) {
			t.Fatal("blocked last-provider purge edited runtime config")
		}

		res, err := mgr.Remove(ctx, RemoveRequest{Name: "custom", Purge: true, Force: true})
		requireNoError(t, err, "forced last-provider purge")
		if !strings.Contains(strings.Join(res.Warnings, "\n"), "last healthy catalog provider") {
			t.Fatalf("forced last-provider purge warnings = %+v", res.Warnings)
		}
		if pathExists(assetPath) || pathExists(AssetLedgerPath(e.paths, "custom")) ||
			pathExists(e.ledgerPath("custom")) || pathExists(e.symlink("custom")) {
			t.Fatal("forced last-provider purge left plugin or asset state")
		}
		cfgAfter, _ = os.ReadFile(cfgPath)
		if string(cfgAfter) != string(cfgBefore) {
			t.Fatal("forced last-provider purge edited runtime config")
		}
	})
}

func TestPhase2UpdateRequiresCorruptDependency(t *testing.T) {
	e, mgr, bundle, dir := genericWorldWith(t, []genericAssetSpec{
		{id: "base", version: "1.0.0", content: "base"},
		{id: "consumer", version: "1.0.0", content: "consumer-v1", mutate: func(d *CatalogAssetDescriptor) { d.Requires = []string{"base"} }},
	})
	ctx := t.Context()
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{Engine: "custom", Assets: []string{"base", "consumer"}}); err != nil {
		t.Fatalf("install graph: %v", err)
	}
	cfgPath := e.paths.EngineConfigPath("custom")
	cfgBefore, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read config")
	basePath := filepath.Join(e.paths.EngineDataDir("custom"), "base")
	consumerPath := filepath.Join(e.paths.EngineDataDir("custom"), "consumer")
	requireNoError(t, os.WriteFile(filepath.Join(basePath, "model.bin"), []byte("tampered"), 0o644), "corrupt base")
	index2, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{
		{id: "base", version: "1.0.0", content: "base"},
		{id: "consumer", version: "2.0.0", content: "consumer-v2", mutate: func(d *CatalogAssetDescriptor) { d.Requires = []string{"base"} }},
	})
	mgr2 := catalogMgr(e, index2, func(o *Options) { o.Host = genericTestHost() })
	_, err = UpdateAssets(ctx, mgr2, AssetUpdateRequest{Engine: "custom", Assets: []string{"consumer"}, Yes: true})
	if err == nil {
		t.Fatal("update accepted corrupt unselected dependency")
	}
	assertExitCode(t, err, configedit.ExitValidation)
	if !strings.Contains(err.Error(), "requires base") {
		t.Fatalf("corrupt dependency error = %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(consumerPath, "model.bin")); string(got) != "consumer-v1" {
		t.Fatalf("rejected update modified consumer: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(basePath, "model.bin")); string(got) != "tampered" {
		t.Fatalf("rejected update modified base: %q", got)
	}
	cfgAfter, _ := os.ReadFile(cfgPath)
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatal("rejected update modified runtime config")
	}
	ledger, _ := LoadAssetLedger(e.paths, "custom")
	if ledger.Assets["consumer"].AssetVersion != "1.0.0" || ledger.Assets["base"].AssetVersion != "1.0.0" {
		t.Fatalf("rejected update changed ledger versions: %+v", ledger.Assets)
	}
}

func TestPhase2RefreshAssetsNoSeedsNoAutoInstall(t *testing.T) {
	e, mgr, bundle, dir := genericWorldWith(t, []genericAssetSpec{{id: "voice-small", version: "1.0.0", content: "model-v1"}})
	ctx := t.Context()
	if _, err := InstallAssets(ctx, mgr, AssetInstallRequest{
		Engine: "custom", Assets: []string{"voice-small"},
		InstallOptions: map[string]string{"model_tag": "large", "enable": "true"},
	}); err != nil {
		t.Fatalf("install asset: %v", err)
	}
	cfgPath := e.paths.EngineConfigPath("custom")
	cfgBefore, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read config")
	index2, _ := genericCatalogWithAssets(t, e, bundle, dir, []genericAssetSpec{
		{id: "voice-small", version: "2.0.0", content: "model-v2"},
		{id: "voice-extra", version: "1.0.0", content: "model-extra", mutate: func(d *CatalogAssetDescriptor) { d.Recommended = true }},
	})
	mgr2 := catalogMgr(e, index2, func(o *Options) { o.Host = genericTestHost() })

	res, err := mgr2.Update(ctx, UpdateRequest{Name: "custom", RefreshAssets: true, Yes: true})
	requireNoError(t, err, "refresh assets update")
	if !res.Changed || res.Action != "updated" {
		t.Fatalf("refresh update result = %+v", res)
	}
	assetPath := filepath.Join(e.paths.EngineDataDir("custom"), "voice-small")
	if got, _ := os.ReadFile(filepath.Join(assetPath, "model.bin")); string(got) != "model-v2" {
		t.Fatalf("refreshed asset tree = %q", got)
	}
	ledger, err := LoadAssetLedger(e.paths, "custom")
	requireNoError(t, err, "load ledger after refresh")
	if ledger.Assets["voice-extra"] != nil || pathExists(filepath.Join(e.paths.EngineDataDir("custom"), "voice-extra")) {
		t.Fatal("refresh auto-installed a new catalog asset")
	}
	cfgAfter, _ := os.ReadFile(cfgPath)
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatalf("refresh modified runtime config:\nbefore %q\nafter  %q", cfgBefore, cfgAfter)
	}

	// Refresh with changed install options also runs with seeds disabled;
	// custom_model must remain "large" even if the new option is "small".
	res, err = mgr2.Update(ctx, UpdateRequest{
		Name: "custom", RefreshAssets: true,
		AssetOptions: map[string]string{"model_tag": "small"}, Yes: true,
	})
	requireNoError(t, err, "refresh with changed options")
	cfgAfter, _ = os.ReadFile(cfgPath)
	if string(cfgAfter) != string(cfgBefore) {
		t.Fatalf("option refresh seeded runtime config:\nbefore %q\nafter  %q", cfgBefore, cfgAfter)
	}
	ledger, _ = LoadAssetLedger(e.paths, "custom")
	if ledger.Assets["voice-small"] == nil || ledger.Assets["voice-small"].InstallOptions["model_tag"] != "small" {
		t.Fatalf("option refresh did not reinstall with new option: %+v", ledger.Assets["voice-small"])
	}
	if len(res.AssetSeeds) != 0 {
		t.Fatalf("option refresh reported seeds: %+v", res.AssetSeeds)
	}
}
