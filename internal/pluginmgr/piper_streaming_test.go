package pluginmgr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
	"voicego/internal/runtime"
)

const piperStreamingEngine = "piper-streaming"

const piperStreamingTemplate = `# voicego-engine-piper-streaming plugin config (ADR-0020).
# Every key is optional with a documented default.
models_path = ""
# default_voice = "en_US-amy-low"
# default_language = "en-US"
num_threads = 4
load = "eager"
# preload_voices = []
`

func piperStreamingSchema() *enginehost.PluginConfigSchema {
	return &enginehost.PluginConfigSchema{
		Schema: 1,
		Fields: []enginehost.PluginConfigField{
			{Key: "models_path", Type: "path", Default: json.RawMessage(`""`), Group: "models"},
			{Key: "default_voice", Type: "string", Default: json.RawMessage(`""`), Group: "voices"},
			{Key: "default_language", Type: "string", Default: json.RawMessage(`""`), Group: "voices"},
			{Key: "num_threads", Type: "integer", Default: json.RawMessage(`4`), Min: json.RawMessage(`0`), Group: "latency"},
			{Key: "preload_voices", Type: "string_list", Group: "voices"},
			{Key: "load", Type: "string", Enum: json.RawMessage(`["lazy","eager"]`), Default: json.RawMessage(`"eager"`), Group: "runtime"},
		},
	}
}

func piperStreamingRuntime() *ManifestRuntime {
	return &ManifestRuntime{Requirements: []Requirement{
		{
			ID: "piper_streaming_libespeak_ng", Kind: "library",
			Soname: "libespeak-ng.so.1", ProvidedBy: []string{"bundled"},
			BundledPath: "lib/libespeak-ng.so.1",
		},
		{
			ID: "piper_streaming_libonnxruntime", Kind: "library",
			Soname: "libonnxruntime.so", ProvidedBy: []string{"bundled"},
			BundledPath: "lib/libonnxruntime.so",
		},
		{
			ID: "piper_streaming_models", Kind: "model_dir",
			ConfigKey: "models_path", Default: "~/.local/share/voicego/models-streaming",
			ProvidedBy:     []string{"catalog", "user"},
			Format:         "pre-split Piper VITS streaming bundle directories containing encoder.onnx, decoder.onnx, tokens.txt, one *.onnx.json sidecar, split.json and espeak-ng-data/",
			SizeHint:       "65 MB or more per voice bundle",
			HintURL:        "https://github.com/Ravino/voicego",
			Optional:       false,
			SystemPackages: nil,
		},
	}}
}

func piperStreamingAssets() *ManifestAssets {
	additional := false
	return &ManifestAssets{
		ContractVersion: AssetContractVersion,
		Kinds: map[string]ManifestAssetKind{
			"piper_streaming_model": {
				Class: AssetClassData,
				Display: ManifestAssetDisplay{
					Singular: "streaming model", Plural: "streaming models",
				},
				Binding: ManifestAssetBinding{
					Requirement: "piper_streaming_models", RuntimeKey: "models_path",
					Root: BindingRootReqs, PathPolicy: PathPolicyComp,
				},
				Layout: ManifestAssetLayout{
					Validator: "generic_tree",
					Required: []string{
						"encoder.onnx", "decoder.onnx", "tokens.txt",
						"espeak-ng-data/", "split.json", "*.onnx.json",
					},
					Forbidden: []string{"*.tar*"},
				},
				InstallOptions: &ManifestInstallOptions{
					Type:                 AssetOptionObject,
					AdditionalProperties: &additional,
					Properties: map[string]ManifestOptionProperty{
						"variant":         {Type: "string", EnumSource: "artifacts.variant"},
						"initial_default": {Type: "bool", Default: json.RawMessage(`true`)},
					},
				},
				Seeds: []ManifestAssetSeed{
					{RuntimeKey: "default_voice", ValueFrom: "asset.voice", OnlyIfOption: "initial_default"},
					{RuntimeKey: "default_language", ValueFrom: "asset.language", OnlyIfOption: "initial_default"},
				},
			},
		},
	}
}

// piperStreamingBundle builds a schema-2 bundle mirroring the manifest emitted
// by cmd/voicego-engine-piper-streaming/build_bundle.py.
func piperStreamingBundle(t *testing.T, e *testEnv) (string, *Manifest) {
	t.Helper()
	return e.bundle(bundleSpec{
		Engine:      piperStreamingEngine,
		Version:     "1.0.1",
		DisplayName: "Piper Streaming (split VITS, ONNX Runtime)",
		Description: "Optional streaming Piper VITS speech engine with pre-split ONNX encoder/decoder models, direct ONNX Runtime 1.24.4 and a pinned eSpeak NG phonemizer.",
		Sign:        true,
		Load:        "eager",
		MinVoicego:  "2.8.0",
		NoTemplate:  true,
		Voices:      &ManifestVoices{Mode: "dynamic"},
		Schema:      piperStreamingSchema(),
		Assets:      piperStreamingAssets(),
		Runtime:     piperStreamingRuntime(),
		Extras: map[string]tarFixtureFile{
			"piper-streaming.example.toml": {
				Data: []byte(piperStreamingTemplate), Mode: 0o644,
			},
			"lib/libespeak-ng.so.1": {
				Data: []byte("fixture espeak-ng shared object"), Mode: 0o755,
			},
			"lib/libonnxruntime.so": {
				Data: []byte("fixture onnxruntime shared object"), Mode: 0o755,
			},
		},
		Mutate: func(m *Manifest) {
			m.Source = &ManifestSource{
				URL: "https://github.com/Ravino/voicego", Revision: "8c01a57b9397",
			}
			m.Tags = []string{"piper-streaming", "piper", "piper_streaming_real"}
			m.EngineDefaults.ConfigTemplate = "piper-streaming.example.toml"
			m.Compatibility.EngineProtocol.MinMinor = 3
		},
	})
}

func piperStreamingModelFiles() []tarFixtureFile {
	return []tarFixtureFile{
		{Name: "en_US-amy-low/encoder.onnx", Data: []byte("fixture encoder"), Mode: 0o644},
		{Name: "en_US-amy-low/decoder.onnx", Data: []byte("fixture decoder"), Mode: 0o644},
		{Name: "en_US-amy-low/tokens.txt", Data: []byte("_ 0\n^ 1\n$ 2\n"), Mode: 0o644},
		{Name: "en_US-amy-low/split.json", Data: []byte(`{"schema_version":1}`), Mode: 0o644},
		{Name: "en_US-amy-low/en_US-amy-low.onnx.json", Data: []byte(`{"audio":{"sample_rate":22050}}`), Mode: 0o644},
		{Name: "en_US-amy-low/espeak-ng-data/phondata", Data: []byte("x"), Mode: 0o644},
		{Name: "en_US-amy-low/espeak-ng-data/phonindex", Data: []byte("x"), Mode: 0o644},
		{Name: "en_US-amy-low/espeak-ng-data/phontab", Data: []byte("x"), Mode: 0o644},
		{Name: "en_US-amy-low/espeak-ng-data/intonations", Data: []byte("x"), Mode: 0o644},
	}
}

type piperStreamingWorld struct {
	e        *testEnv
	bundle   string
	manifest *Manifest
	index    string
}

func newPiperStreamingWorld(t *testing.T) *piperStreamingWorld {
	t.Helper()
	e := newTestEnv(t)
	bundle, manifest := piperStreamingBundle(t, e)

	assetDir := filepath.Join(e.parent, "assets")
	archive := filepath.Join(assetDir, "en_US-amy-low-1.0.0.tar.gz")
	writeTarGzFixture(t, archive, piperStreamingModelFiles())
	base := serveFixtureAssets(t, assetDir)
	desc := genericAssetDescriptor(t, "en_US-amy-low", "1.0.0", archive,
		base+"/"+filepath.Base(archive), func(d *CatalogAssetDescriptor) {
			d.Kind = "piper_streaming_model"
			d.RequiresPlugin = ">=1.0.0 <2.0.0"
			d.MinVoicego = "2.8.0"
			d.DisplayName = "Piper streaming voice en_US-amy-low"
			d.Description = "Split streaming model fixture"
			d.InstallPath = "en_US-amy-low"
			d.Voice = "en_US-amy-low"
			d.Language = "en-US"
			d.Recommended = true
			d.Artifacts[0].Variant = "int8"
		})

	cat := buildCatalogFixture(t, catalogPluginSpec{
		Key:          piperStreamingEngine,
		DisplayName:  "Piper Streaming (split VITS, ONNX Runtime)",
		Description:  "Optional streaming Piper VITS speech engine.",
		PublisherKey: e.pubB64,
		SourceRepo:   "https://github.com/Ravino/voicego",
		Versions:     map[string]string{"1.0.1": bundle},
		MinVoicego:   "2.8.0",
		Voices:       json.RawMessage(`{"mode":"dynamic"}`),
		ConfigSchema: mustMarshalJSON(t, piperStreamingSchema()),
		Assets:       []CatalogAssetDescriptor{desc},
	})
	index, _, _ := e.catalog(cat, true)
	return &piperStreamingWorld{
		e: e, bundle: bundle, manifest: manifest, index: index,
	}
}

func (w *piperStreamingWorld) manager(adjust ...func(*Options)) *Manager {
	opts := []func(*Options){func(o *Options) {
		o.CatalogURL = w.index
		o.Version = "2.8.2"
		o.Host = genericTestHost()
	}}
	opts = append(opts, adjust...)
	return w.e.manager(opts...)
}

func mustMarshalJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return data
}

func TestPiperStreamingSchema2BundleTemplateAndHostGate(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := piperStreamingBundle(t, e)
	ring, err := LocalTrustRing(e.trustKeyPath, nil, os.Getenv)
	requireNoError(t, err, "trust ring")

	_, err = InspectBundle(bundle, ring, false, "2.7.0")
	if err == nil {
		t.Fatal("min_voicego 2.8.0 bundle accepted by 2.7.0 host")
	}
	if !strings.Contains(err.Error(), "2.8") {
		t.Fatalf("host gate error = %v, want min voicego diagnostic", err)
	}
	if _, err := InspectBundle(bundle, ring, false, "2.8.2"); err != nil {
		t.Fatalf("InspectBundle piper-streaming at 2.8.2: %v", err)
	}

	vb, err := InspectBundle(bundle, ring, false, "2.8.2")
	requireNoError(t, err, "inspect piper-streaming bundle")
	if !vb.Signed || vb.Manifest.Engine != piperStreamingEngine || vb.Manifest.SchemaVersion != 2 {
		t.Fatalf("verified bundle = signed=%v engine=%q schema=%d", vb.Signed, vb.Manifest.Engine, vb.Manifest.SchemaVersion)
	}
	if vb.Manifest.Compatibility == nil || vb.Manifest.Compatibility.MinVoicego != "2.8.0" {
		t.Fatalf("compatibility = %+v", vb.Manifest.Compatibility)
	}
	if vb.Manifest.EngineDefaults == nil || vb.Manifest.EngineDefaults.Load != "eager" ||
		vb.Manifest.EngineDefaults.ConfigTemplate != "piper-streaming.example.toml" {
		t.Fatalf("engine_defaults = %+v", vb.Manifest.EngineDefaults)
	}
	if got := vb.TemplateRelPath(); got != "piper-streaming.example.toml" {
		t.Fatalf("template path = %q", got)
	}
	if len(vb.LicenseFiles()) == 0 {
		t.Fatal("bundle has no license files")
	}
	if len(vb.Manifest.Runtime.Requirements) != 3 {
		t.Fatalf("requirements = %+v, want 3", vb.Manifest.Runtime.Requirements)
	}
	if _, ok := vb.Manifest.Assets.Kinds["piper_streaming_model"]; !ok {
		t.Fatalf("asset kinds = %+v, want piper_streaming_model", vb.Manifest.Assets.Kinds)
	}

	dest := t.TempDir()
	requireNoError(t, vb.ExtractTo(dest), "extract piper-streaming bundle")
	tplPath := filepath.Join(dest, "piper-streaming.example.toml")
	tpl, err := os.ReadFile(tplPath)
	requireNoError(t, err, "read extracted template")
	warnings, err := ValidateConfigBytes(piperStreamingEngine, tpl, vb.Manifest.RuntimeConfig)
	requireNoError(t, err, "validate piper-streaming template conformance")
	if len(warnings) != 0 {
		t.Fatalf("template conformance warnings = %v", warnings)
	}
	for _, rel := range []string{
		"lib/libespeak-ng.so.1", "lib/libonnxruntime.so",
	} {
		if !pathExists(filepath.Join(dest, filepath.FromSlash(rel))) {
			t.Fatalf("extracted bundle missing bundled library %s", rel)
		}
	}
}

func TestPiperStreamingFreshInstallDryRunPreview(t *testing.T) {
	w := newPiperStreamingWorld(t)
	mgr := w.manager()

	res, err := mgr.Install(t.Context(), InstallRequest{
		Name: piperStreamingEngine, Version: "1.0.1", Recommended: true,
		AssetOptions: map[string]string{"variant": "int8"},
		DryRun:       true, Yes: true,
	})
	requireNoError(t, err, "piper-streaming fresh-install dry-run")

	if !res.DryRun || res.Plan == nil || res.Changed {
		t.Fatalf("dry-run result = dry_run=%v plan=%v changed=%v", res.DryRun, res.Plan, res.Changed)
	}
	if res.Plan.Engine != piperStreamingEngine || res.Plan.Version != "1.0.1" {
		t.Fatalf("plan identity = %+v", res.Plan)
	}
	if res.Plan.VersionDir != w.e.versionDir(piperStreamingEngine, "1.0.1") {
		t.Fatalf("plan version dir = %q", res.Plan.VersionDir)
	}
	if res.Plan.ConfigPath != w.e.paths.EngineConfigPath(piperStreamingEngine) || !res.Plan.ConfigSeed {
		t.Fatalf("plan config = path %q seed %v", res.Plan.ConfigPath, res.Plan.ConfigSeed)
	}
	if res.Plan.DropInPath != w.e.dropIn(piperStreamingEngine) || !strings.Contains(res.Plan.DropInContent, "eager") {
		t.Fatalf("plan drop-in = path %q content %q", res.Plan.DropInPath, res.Plan.DropInContent)
	}
	if len(res.Plan.Assets) != 1 {
		t.Fatalf("plan assets = %+v, want one", res.Plan.Assets)
	}
	asset := res.Plan.Assets[0]
	if asset.ID != "en_US-amy-low" || asset.Kind != "piper_streaming_model" ||
		asset.Action != "install" || asset.Installed {
		t.Fatalf("plan asset = %+v", asset)
	}
	if got := asset.InstallOptions["variant"]; got != "int8" {
		t.Fatalf("plan variant = %#v, want int8", got)
	}
	if got := asset.InstallOptions["initial_default"]; got != true {
		t.Fatalf("plan initial_default = %#v, want true", got)
	}
	if v, ok := previewSeedValue(res.Plan.AssetSeeds, "default_voice"); !ok || v != "en_US-amy-low" {
		t.Fatalf("plan seeds = %+v, want default_voice=en_US-amy-low", res.Plan.AssetSeeds)
	}
	if v, ok := previewSeedValue(res.Plan.AssetSeeds, "default_language"); !ok || v != "en-US" {
		t.Fatalf("plan seeds = %+v, want default_language=en-US", res.Plan.AssetSeeds)
	}
	previewSkipped := map[string]string{}
	for _, s := range res.Plan.AssetSkipped {
		previewSkipped[s.RuntimeKey] = s.Reason
	}
	if previewSkipped["models_path"] != "key_present" {
		t.Fatalf("skipped seeds = %+v, want models_path key_present", res.Plan.AssetSkipped)
	}
	if res.Plan.Requirements == nil {
		t.Fatal("plan has no requirement report")
	}
	assertPreviewNoWrites(t, w.e, piperStreamingEngine, "1.0.1")

	noSeeds, err := mgr.Install(t.Context(), InstallRequest{
		Name: piperStreamingEngine, Version: "1.0.1", Recommended: true,
		AssetOptions: map[string]string{"initial_default": "false"},
		DryRun:       true, Yes: true,
	})
	requireNoError(t, err, "piper-streaming dry-run without initial default")
	if _, ok := previewSeedValue(noSeeds.Plan.AssetSeeds, "default_voice"); ok {
		t.Fatalf("initial_default=false still plans default_voice seed: %+v", noSeeds.Plan.AssetSeeds)
	}
	if _, ok := previewSeedValue(noSeeds.Plan.AssetSeeds, "default_language"); ok {
		t.Fatalf("initial_default=false still plans default_language seed: %+v", noSeeds.Plan.AssetSeeds)
	}
	skipped := map[string]string{}
	for _, s := range noSeeds.Plan.AssetSkipped {
		skipped[s.RuntimeKey] = s.Reason
	}
	if skipped["default_voice"] != "condition_not_met" ||
		skipped["default_language"] != "condition_not_met" {
		t.Fatalf("initial_default=false skipped seeds = %+v", noSeeds.Plan.AssetSkipped)
	}
	assertPreviewNoWrites(t, w.e, piperStreamingEngine, "1.0.1")
}

func TestPiperStreamingFreshInstallSeedsConfigInstallsModelAndReloads(t *testing.T) {
	w := newPiperStreamingWorld(t)
	e := w.e

	rt := e.writeRuntimeFixture(t, 1)
	sig := &fakeSignaler{hook: reloadOutcomeHook(e, rt, runtime.OutcomeAccepted)}
	mgr := w.manager(func(o *Options) {
		o.EUID = os.Geteuid()
		o.Signaler = sig
		o.Wait = 2 * time.Second
	})

	res, err := mgr.Install(t.Context(), InstallRequest{
		Name: piperStreamingEngine, Version: "1.0.1", Recommended: true,
		AssetOptions: map[string]string{"variant": "int8"}, Yes: true,
	})
	requireNoError(t, err, "piper-streaming fresh install")

	if !res.Changed || res.Engine != piperStreamingEngine || res.Version != "1.0.1" {
		t.Fatalf("install result = %+v", res)
	}
	if !res.ConfigSeeded || res.ConfigPath != e.paths.EngineConfigPath(piperStreamingEngine) {
		t.Fatalf("config seed = seeded=%v path=%q", res.ConfigSeeded, res.ConfigPath)
	}
	if res.Reload == nil || !res.Reload.Attempted || res.Reload.ExitCode != 0 ||
		res.Reload.Reason != "daemon reloaded" || res.Reload.Result == nil ||
		!res.Reload.Result.Waited || res.Reload.Result.Outcome != runtime.OutcomeAccepted ||
		res.Reload.Result.Record == nil || res.Reload.Result.Record.Generation != 2 {
		t.Fatalf("reload outcome = %+v result=%+v", res.Reload, res.Reload.Result)
	}
	if sig.count() != 1 {
		t.Fatalf("signal count = %d, want 1", sig.count())
	}

	if got := symlinkTarget(t, e.symlink(piperStreamingEngine)); got != symlinkTargetFor(piperStreamingEngine, "1.0.1") {
		t.Fatalf("active symlink target = %q, want %q", got, symlinkTargetFor(piperStreamingEngine, "1.0.1"))
	}
	if !pathExists(filepath.Join(e.versionDir(piperStreamingEngine, "1.0.1"), "lib", "libonnxruntime.so")) {
		t.Fatal("bundled onnxruntime library missing from version dir")
	}

	dropIn, err := os.ReadFile(e.dropIn(piperStreamingEngine))
	requireNoError(t, err, "read piper-streaming drop-in")
	if !strings.Contains(string(dropIn), "eager") ||
		!strings.Contains(string(dropIn), e.paths.EngineConfigPath(piperStreamingEngine)) {
		t.Fatalf("drop-in = %s", dropIn)
	}

	cfg, err := os.ReadFile(e.paths.EngineConfigPath(piperStreamingEngine))
	requireNoError(t, err, "read seeded piper-streaming config")
	cfgMap := decodeConfigMap(cfg)
	if got := cfgMap["models_path"]; got != "" {
		t.Fatalf("models_path = %#v, want template empty value preserved", got)
	}
	if got := cfgMap["default_voice"]; got != "en_US-amy-low" {
		t.Fatalf("default_voice = %#v, want en_US-amy-low", got)
	}
	if got := cfgMap["default_language"]; got != "en-US" {
		t.Fatalf("default_language = %#v, want en-US", got)
	}
	if got := cfgMap["num_threads"]; got != float64(4) && got != int64(4) {
		t.Fatalf("num_threads = %#v, want 4", got)
	}
	if strings.Contains(string(cfg), "~") {
		t.Fatalf("seeded config persisted unexpanded tilde: %s", cfg)
	}

	if len(res.Assets) != 1 || res.Assets[0].ID != "en_US-amy-low" ||
		res.Assets[0].Action != "install" || !res.Assets[0].Installed {
		t.Fatalf("asset actions = %+v", res.Assets)
	}
	modelRoot := filepath.Join(os.Getenv("HOME"), ".local", "share", "voicego", "models-streaming")
	modelDest := filepath.Join(modelRoot, "en_US-amy-low")
	for _, rel := range []string{
		"encoder.onnx", "decoder.onnx", "tokens.txt", "split.json",
		"en_US-amy-low.onnx.json", "espeak-ng-data/phondata",
	} {
		if !pathExists(filepath.Join(modelDest, filepath.FromSlash(rel))) {
			t.Fatalf("installed model missing %s under %s", rel, modelDest)
		}
	}

	skipped := map[string]AssetSeedView{}
	for _, s := range res.AssetSkipped {
		skipped[s.RuntimeKey] = s
	}
	if s, ok := skipped["models_path"]; !ok || s.Reason != "key_present" {
		t.Fatalf("models_path skipped seed = %+v (all=%+v)", s, skipped)
	}
	seeded := map[string]AssetSeedView{}
	for _, s := range res.AssetSeeds {
		seeded[s.RuntimeKey] = s
	}
	if seeded["default_voice"].Value != "en_US-amy-low" ||
		seeded["default_language"].Value != "en-US" {
		t.Fatalf("asset seeds = %+v", res.AssetSeeds)
	}

	ledger, err := LoadAssetLedger(e.paths, piperStreamingEngine)
	requireNoError(t, err, "load piper-streaming asset ledger")
	entry := ledger.Assets["en_US-amy-low"]
	if entry == nil {
		t.Fatal("asset ledger missing en_US-amy-low")
	}
	if entry.Kind != "piper_streaming_model" || entry.InstallOptions["variant"] != "int8" {
		t.Fatalf("ledger entry = %+v", entry)
	}
	if res.Requirements == nil || len(res.Requirements.Missing) != 0 {
		t.Fatalf("requirements after install = %+v", res.Requirements)
	}
	for _, req := range piperRequirements(res.Requirements) {
		if !req.Satisfied {
			t.Fatalf("requirement %s unsatisfied: %+v", req.ID, req)
		}
	}

	// Views resolve the plugin, schema, asset kind and seeded config.
	list, err := mgr.List(t.Context(), ListOptions{Installed: true, Available: true})
	requireNoError(t, err, "list piper-streaming")
	var summary *PluginSummary
	for i := range list.Plugins {
		if list.Plugins[i].Engine == piperStreamingEngine {
			summary = &list.Plugins[i]
		}
	}
	if summary == nil || !summary.Installed || !summary.Managed || !summary.Configured ||
		summary.Version != "1.0.1" {
		t.Fatalf("list summary = %+v (all=%+v)", summary, list.Plugins)
	}
	info, err := mgr.Info(t.Context(), piperStreamingEngine, InfoOptions{})
	requireNoError(t, err, "info piper-streaming")
	if info.Engine != piperStreamingEngine || !info.Installed ||
		info.Manifest == nil || info.Manifest.SchemaVersion != 2 ||
		info.Manifest.EngineDefaults == nil || info.Manifest.EngineDefaults.Load != "eager" ||
		info.SchemaSummary == nil || !info.SchemaSummary.Supported ||
		info.SchemaSummary.SchemaVersion != 1 || info.SchemaSummary.FieldCount != 6 ||
		info.ConfigSchema == nil {
		t.Fatalf("info = %+v manifest=%+v schema=%+v", info, info.Manifest, info.SchemaSummary)
	}
	if len(info.Assets) != 1 || info.Assets[0].Kind != "piper_streaming_model" {
		t.Fatalf("info assets = %+v", info.Assets)
	}
	if info.Requirements == nil || len(info.Requirements.Missing) != 0 {
		t.Fatalf("info requirements = %+v", info.Requirements)
	}
	search, err := mgr.Search(t.Context(), SearchOptions{Query: "piper"})
	requireNoError(t, err, "search piper-streaming")
	found := false
	for _, p := range search.Plugins {
		if p.Engine == piperStreamingEngine {
			found = true
		}
	}
	if !found {
		t.Fatalf("search results = %+v, want piper-streaming", search.Plugins)
	}
}

func piperRequirements(rep *RequirementReport) []RequirementStatus {
	if rep == nil {
		return nil
	}
	return rep.Requirements
}
