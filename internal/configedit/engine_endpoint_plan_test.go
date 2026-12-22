package configedit

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	enginehost "voicego/internal/plugin"
	"voicego/internal/tomlspan"
)

func TestEngineVerbsAndRootSelectors(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// ListEngines reflects the root fixture and plugin schema metadata.
	f.setEngineResolvers(map[string]EngineMetadata{
		"alpha": {Found: true, HasSchema: true, SchemaVersion: 1, Schema: pluginSchema(
			enginehost.PluginConfigField{Key: "voice", Type: "string"},
		)},
		"beta": {Found: true, HasSchema: true, SchemaVersion: 1, Schema: pluginSchema(
			enginehost.PluginConfigField{Key: "voice", Type: "string"},
		)},
	})
	infos, err := f.svc.ListEngines(ctx)
	if err != nil {
		t.Fatalf("ListEngines: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("engines = %+v", infos)
	}
	alpha := infos[0]
	if alpha.Name != "alpha" || alpha.Source != "root" || alpha.DropIn || !alpha.Enabled || !alpha.EnabledSet {
		t.Fatalf("alpha info = %+v", alpha)
	}
	if alpha.Config != f.enginePath || alpha.SchemaVersion != 1 {
		t.Fatalf("alpha info = %+v", alpha)
	}
	if more, err := f.svc.Engines(ctx); err != nil || len(more) != 1 {
		t.Fatalf("Engines = %+v, %v", more, err)
	}

	// Add engine renders fields in canonical order and appends a block.
	betaConfig := filepath.Join(f.paths.EngineConfigDir(), "beta.toml")
	testWrite(t, betaConfig, []byte("voice = \"de\"\n"), 0o600)
	cs := f.plan(Edit{Op: OpAddEngine, Engine: &EngineSpec{
		Name: "beta", Enabled: boolPtr(true), Load: "lazy",
		Config: betaConfig, Validate: "strict", OutputModule: "null",
	}})
	if len(cs.Summary) == 0 || cs.Summary[0] != "add engine beta" {
		t.Fatalf("add summary = %+v", cs.Summary)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("add engine apply: %v", err)
	}
	rootAfter := string(testRead(t, f.rootPath))
	wantStanza := "[[engines.engine]]\nname = \"beta\"\nenabled = true\nload = \"lazy\"\nconfig = " +
		tomlspan.FormatString(betaConfig) + "\nvalidate = \"strict\"\noutput_module = \"null\"\n"
	if !strings.HasSuffix(rootAfter, wantStanza) {
		t.Fatalf("root after add = %q", rootAfter)
	}
	infos, err = f.svc.ListEngines(ctx)
	if err != nil || len(infos) != 2 || infos[1].Name != "beta" || !infos[1].Enabled {
		t.Fatalf("engines after add: %+v, %v", infos, err)
	}
	if infos[1].Load != "lazy" || infos[1].Validate != "strict" || infos[1].OutputModule != "null" {
		t.Fatalf("beta info = %+v", infos[1])
	}

	// Disable and re-enable preserve all other root text bytes.
	cs = f.plan(Edit{Op: OpDisableEngine, Name: "beta"})
	if len(cs.Files) != 1 || !strings.Contains(string(cs.Files[0].After), "enabled = false") {
		t.Fatalf("disable change = %+v", cs.Files)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("disable apply: %v", err)
	}
	if got := string(testRead(t, f.rootPath)); !strings.Contains(got, "# keep this comment") || !strings.Contains(got, "enabled = false") {
		t.Fatalf("root after disable = %q", got)
	}
	infos, err = f.svc.ListEngines(ctx)
	if err != nil || len(infos) != 2 || infos[1].Enabled {
		t.Fatalf("after disable: %+v, %v", infos, err)
	}
	f.apply(Edit{Op: OpEnableEngine, Name: "beta"})
	infos, _ = f.svc.ListEngines(ctx)
	if len(infos) != 2 || !infos[1].Enabled || !infos[1].EnabledSet {
		t.Fatalf("after enable: %+v", infos)
	}

	// Duplicate and invalid specs are rejected at plan time.
	wantErrContains(t, f.planErr(Edit{Op: OpAddEngine, Engine: &EngineSpec{Name: "alpha"}}), "already exists")
	wantExit(t, f.planErr(Edit{Op: OpAddEngine, Engine: &EngineSpec{Name: "bad/name"}}), ExitValidation)
	wantErrContains(t, f.planErr(Edit{Op: OpAddEngine, Engine: &EngineSpec{Name: "gamma", Load: "fast"}}), "invalid load")
	wantErrContains(t, f.planErr(Edit{Op: OpAddEngine, Engine: &EngineSpec{Name: "gamma", Validate: "loud"}}), "invalid validate")
	wantExit(t, f.planErr(Edit{Op: OpAddEngine, Name: ""}), ExitUsage)

	// Root entry selectors support enabled/load/config/validate/output_module.
	cs = f.plan(Edit{Selector: "engines.engine.alpha.load", Value: "lazy"})
	if !strings.Contains(string(cs.Files[0].After), "load = \"lazy\"") {
		t.Fatalf("root engine selector after = %q", cs.Files[0].After)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("root selector apply: %v", err)
	}
	cs = f.plan(Edit{Op: OpUnset, Selector: "engines.engine.alpha.load"})
	if strings.Count(string(cs.Files[0].After), "load = \"lazy\"") != 1 {
		t.Fatalf("root engine unset after = %q", cs.Files[0].After)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("root selector unset apply: %v", err)
	}
	wantErrContains(t, f.planErr(Edit{Op: OpUnset, Selector: "engines.engine.alpha.validate"}), "is not set")
	wantErrContains(t, f.planErr(Edit{Selector: "engines.engine.alpha.name", Value: "x"}), "read-only")
	wantErrContains(t, f.planErr(Edit{Selector: "engines.engine.alpha.unknown", Value: "x"}), "unknown engine stanza field")
	wantErrContains(t, f.planErr(Edit{Selector: "engines.engine.missing.load", Value: "lazy"}), "does not name a configured")
	wantErrContains(t, f.planErr(Edit{Selector: "engines.engine.alpha.load.deep", Value: "lazy"}), "not nested")
	wantErrContains(t, f.planErr(Edit{Selector: "engines.engine", Value: "x"}), "does not name a configured root")

	// Remove engine drops its block and keeps the other entry.
	cs = f.plan(Edit{Op: OpRemoveEngine, Name: "beta"})
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("remove engine apply: %v", err)
	}
	if strings.Contains(string(testRead(t, f.rootPath)), "beta") {
		t.Fatalf("beta still in root")
	}
	wantErrContains(t, f.planErr(Edit{Op: OpRemoveEngine, Name: "beta"}), "not a root")
}

func TestEngineConfigSelectorsAndPluginSchema(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// Existing keys need no --allow-new-key; new keys require it without a schema.
	wantErrContains(t, f.planErr(Edit{Selector: "engine.alpha.newkey", Value: "x"}), "new key requires --allow-new-key")
	cs := f.plan(Edit{Selector: "engine.alpha.voice", Value: "de"})
	if len(cs.Files) != 1 || string(cs.Files[0].After) != "voice = \"de\"\n" {
		t.Fatalf("engine config change = %+v", cs.Files)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("apply engine config: %v", err)
	}
	wantExit(t, f.planErr(Edit{Selector: "engine.alpha.voice", Value: 5}), ExitValidation)
	wantExit(t, f.planErr(Edit{Selector: "engine.alpha.voice"}), ExitValidation)
	if got := string(testRead(t, f.enginePath)); got != "voice = \"de\"\n" {
		t.Fatalf("engine file = %q", got)
	}

	// Plugin schema v1 drives typing, ranges and unknown-key policy.
	md := EngineMetadata{
		Found: true, HasSchema: true, SchemaVersion: 1,
		Schema: &enginehost.PluginConfigSchema{Schema: 1, Fields: []enginehost.PluginConfigField{
			{Key: "voice", Type: "string", Pattern: `[a-z]{2}`},
			{Key: "rate", Type: "integer", Min: json.RawMessage("10"), Max: json.RawMessage("100")},
			{Key: "nested", Type: "table"},
		}},
	}
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": md})

	cs = f.plan(Edit{Selector: "engine.alpha.rate", Value: "55"})
	if string(cs.Files[0].After) != "voice = \"de\"\nrate = 55\n" {
		t.Fatalf("rate after = %q", cs.Files[0].After)
	}
	wantExit(t, f.planErr(Edit{Selector: "engine.alpha.rate", Value: 5}), ExitValidation)
	wantExit(t, f.planErr(Edit{Selector: "engine.alpha.rate", Value: 101}), ExitValidation)
	wantExit(t, f.planErr(Edit{Selector: "engine.alpha.voice", Value: "ENG"}), ExitValidation)
	wantErrContains(t, f.planErr(Edit{Selector: "engine.alpha.voice", Value: "zzz"}), "pattern")
	wantErrContains(t, f.planErr(Edit{Selector: "engine.alpha.extra", Value: "x"}), "not declared")
	wantErrContains(t, f.planErr(Edit{Selector: "engine.alpha.extra", Value: "x", AllowNewKey: true}), "not declared")

	// Table fields accept inline tables and reject scalars.
	cs = f.plan(Edit{Selector: "engine.alpha.nested", Value: map[string]string{"k": "v"}})
	if !strings.Contains(string(cs.Files[0].After), "nested = { k = \"v\" }") {
		t.Fatalf("table after = %q", cs.Files[0].After)
	}
	wantExit(t, f.planErr(Edit{Selector: "engine.alpha.nested", Value: "nope"}), ExitValidation)

	md.Schema.AdditionalKeys = true
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": md})
	cs = f.plan(Edit{Selector: "engine.alpha.extra", Value: 7})
	if !strings.Contains(string(cs.Files[0].After), "extra = 7") {
		t.Fatalf("additional key after = %q", cs.Files[0].After)
	}

	// Unsupported schema version warns and falls back to generic mode.
	md2 := EngineMetadata{Found: true, HasSchema: true, SchemaVersion: 2, Warning: "unsupported config_schema version; using generic fallback"}
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": md2})
	if _, err := f.svc.Apply(ctx, f.plan(Edit{Selector: "engine.alpha.voice", Value: "fr"}), ApplyOptions{}); err != nil {
		t.Fatalf("apply generic: %v", err)
	}
	cs = f.plan(Edit{Selector: "engine.alpha.newkey", Value: "v", AllowNewKey: true})
	if !reflect.DeepEqual(cs.Warnings, []string{"engine alpha: " + md2.Warning}) {
		t.Fatalf("warnings = %+v", cs.Warnings)
	}

	// Selector validation errors.
	wantErrContains(t, f.planErr(Edit{Selector: "engine.unknown.voice", Value: "de"}), "unknown configured engine")
	wantErrContains(t, f.planErr(Edit{Selector: "engine.alpha", Value: "de"}), "must be engine.<name>")
	wantErrContains(t, f.planErr(Edit{Selector: "engine.alpha.voice.with.dots", Value: "de", AllowNewKey: true}), "unsupported TOML layout")
	wantErrContains(t, f.planErr(Edit{Op: OpUnset, Selector: "engine.alpha.missing"}), "key is not set")

	// A missing engine config needs --create and a valid manifest template.
	if err := os.Remove(f.enginePath); err != nil {
		t.Fatal(err)
	}
	tmpl := []byte("voice = \"en\"\nrate = 20\n")
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": {
		Found: true, HasTemplate: true, Template: tmpl,
		HasSchema: true, SchemaVersion: 1,
		Schema: &enginehost.PluginConfigSchema{Schema: 1, Fields: []enginehost.PluginConfigField{
			{Key: "voice", Type: "string"},
			{Key: "rate", Type: "integer"},
		}},
	}})
	wantErrContains(t, f.planErr(Edit{Selector: "engine.alpha.rate", Value: 30}), "pass --create")
	cs = f.plan(Edit{Selector: "engine.alpha.rate", Value: 30, Create: true})
	if fc := findChange(cs, f.enginePath); fc == nil || fc.Existed || string(fc.After) != "voice = \"en\"\nrate = 30\n" {
		t.Fatalf("create change = %+v", cs.Files)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("apply created engine config: %v", err)
	}
	if got := string(testRead(t, f.enginePath)); got != "voice = \"en\"\nrate = 30\n" {
		t.Fatalf("created config = %q", got)
	}
	if err := os.Remove(f.enginePath); err != nil {
		t.Fatal(err)
	}
	wantErrContains(t, f.planErr(Edit{Op: OpUnset, Selector: "engine.alpha.rate"}), "does not exist")
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": {Found: true}})
	wantErrContains(t, f.planErr(Edit{Selector: "engine.alpha.rate", Value: 1, Create: true}), "no config_template")
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": {Found: true, TemplateErr: os.ErrNotExist}})
	wantErrContains(t, f.planErr(Edit{Selector: "engine.alpha.rate", Value: 1, Create: true}), "config template")
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": {
		Found: true, HasTemplate: true, Template: []byte("rate = 10\n"),
		HasSchema: true, SchemaVersion: 1,
		Schema: &enginehost.PluginConfigSchema{Schema: 1, Fields: []enginehost.PluginConfigField{{Key: "rate", Type: "integer", Min: json.RawMessage("10")}}},
	}})
	// A template that fails schema validation is refused.
	f.setEngineResolvers(map[string]EngineMetadata{"alpha": {
		Found: true, HasTemplate: true, Template: []byte("rate = \"oops\"\n"),
		HasSchema: true, SchemaVersion: 1,
		Schema: &enginehost.PluginConfigSchema{Schema: 1, Fields: []enginehost.PluginConfigField{{Key: "rate", Type: "integer"}}},
	}})
	err := f.planErr(Edit{Selector: "engine.alpha.rate", Value: 20, Create: true})
	wantErrContains(t, err, "template does not validate")
}

func TestEffectiveEngineDropInSelector(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	dir := f.paths.EngineDirs()[0]
	testMkdir(t, dir, 0o700)
	dropCfg := filepath.Join(f.paths.EngineConfigDir(), "beta.toml")
	testWrite(t, dropCfg, []byte("voice = \"de\"\n"), 0o600)
	dropText := "[[engines.engine]]\nname = \"beta\"\nconfig = " + tomlspan.FormatString(dropCfg) + "\n"
	testWrite(t, filepath.Join(dir, "beta.toml"), []byte(dropText), 0o600)
	// A root entry is not shadowed by a drop-in with the same engine name.
	testWrite(t, filepath.Join(dir, "alpha.toml"), []byte("[[engines.engine]]\nname = \"alpha\"\nconfig = \"/nope.toml\"\n"), 0o600)

	infos, err := f.svc.ListEngines(ctx)
	if err != nil {
		t.Fatalf("ListEngines: %v", err)
	}
	if len(infos) != 2 || infos[0].Source != "root" || infos[1].Name != "beta" || infos[1].Source != "drop-in" || !infos[1].DropIn {
		t.Fatalf("engines = %+v", infos)
	}
	if infos[1].SourcePath != filepath.Join(dir, "beta.toml") {
		t.Fatalf("beta source path = %q", infos[1].SourcePath)
	}

	cs := f.plan(Edit{Selector: "engine.beta.voice", Value: "fr"})
	if len(cs.Files) != 1 || filepath.Clean(cs.Files[0].LogicalPath) != filepath.Clean(dropCfg) {
		t.Fatalf("drop-in change = %+v", cs.Files)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("apply drop-in config: %v", err)
	}
	if got := string(testRead(t, dropCfg)); got != "voice = \"fr\"\n" {
		t.Fatalf("drop-in config = %q", got)
	}
	// Root-only selector refuses drop-in entries.
	wantErrContains(t, f.planErr(Edit{Selector: "engines.engine.beta.config", Value: dropCfg}), "does not name a configured")
}

func TestEndpointViewsAndSelectors(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	list, err := f.svc.ListEndpoints(ctx)
	if err != nil {
		t.Fatalf("ListEndpoints: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("endpoints = %+v", list)
	}
	ep := list[0]
	if ep.ID != "null" || ep.Kind != "null" || ep.Path != f.outPath || ep.ResolvedPath != f.outPath ||
		!ep.Included || !ep.Exists || !ep.DefaultOutputModule || ep.EngineOverrides != nil {
		t.Fatalf("endpoint info = %+v", ep)
	}
	if ep.Keys["endpoint"] != "null" || ep.Keys["name"] != "null" {
		t.Fatalf("endpoint keys = %+v", ep.Keys)
	}
	if more, err := f.svc.Endpoints(ctx); err != nil || len(more) != 1 {
		t.Fatalf("Endpoints = %+v, %v", more, err)
	}
	if _, err := f.svc.ShowEndpoint(ctx, " "); err == nil {
		t.Fatal("blank endpoint id accepted")
	} else {
		wantExit(t, err, ExitUsage)
	}
	if _, err := f.svc.ShowEndpoint(ctx, "missing"); err == nil {
		t.Fatal("unknown endpoint accepted")
	} else {
		wantExit(t, err, ExitValidation)
	}
	got, err := f.svc.ShowEndpoint(ctx, "null")
	if err != nil || got.ID != "null" {
		t.Fatalf("ShowEndpoint = %+v, %v", got, err)
	}
	if fi, ok, err := f.svc.FindEndpoint(ctx, "missing"); err != nil || ok || fi.ID != "" {
		t.Fatalf("FindEndpoint missing = %+v, %v, %v", fi, ok, err)
	}
	if fi, ok, err := f.svc.FindEndpoint(ctx, "null"); err != nil || !ok || fi.ID != "null" {
		t.Fatalf("FindEndpoint null = %+v, %v, %v", fi, ok, err)
	}

	// Generic fallback: new keys are inferred, existing keys keep their type.
	cs := f.plan(Edit{Selector: "endpoint.null.custom", Value: 5})
	if !cs.RestartRequired {
		t.Fatal("endpoint edit did not request restart")
	}
	if !strings.Contains(string(cs.Files[0].After), "custom = 5") {
		t.Fatalf("endpoint after = %q", cs.Files[0].After)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("apply endpoint selector: %v", err)
	}
	wantExit(t, f.planErr(Edit{Selector: "endpoint.null.custom", Value: "text"}), ExitValidation)
	cs = f.plan(Edit{Op: OpUnset, Selector: "endpoint.null.custom"})
	if strings.Contains(string(cs.Files[0].After), "custom") {
		t.Fatalf("endpoint unset after = %q", cs.Files[0].After)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("apply endpoint unset: %v", err)
	}
	wantErrContains(t, f.planErr(Edit{Selector: "endpoint.missing.x", Value: 1}), "unknown endpoint id")
	wantErrContains(t, f.planErr(Edit{Selector: "endpoint.null", Value: 1}), "must be endpoint.<id>")
	wantErrContains(t, f.planErr(Edit{Op: OpUnset, Selector: "endpoint.null.missing"}), "key is not set")

	// Typed hints for known output kinds (alsa period_us integer, min 1).
	testWrite(t, f.outPath, []byte("endpoint = \"alsa-main\"\nname = \"alsa\"\nperiod_us = 10000\n"), 0o600)
	cs = f.plan(Edit{Selector: "endpoint.alsa-main.period_us", Value: "5000"})
	if !strings.Contains(string(cs.Files[0].After), "period_us = 5000") {
		t.Fatalf("alsa hint after = %q", cs.Files[0].After)
	}
	wantExit(t, f.planErr(Edit{Selector: "endpoint.alsa-main.period_us", Value: 0}), ExitValidation)
	wantExit(t, f.planErr(Edit{Selector: "endpoint.alsa-main.period_us", Value: "abc"}), ExitValidation)
	cs = f.plan(Edit{Selector: "endpoint.alsa-main.extra_key", Value: "ok"})
	if !strings.Contains(string(cs.Files[0].After), "extra_key = \"ok\"") {
		t.Fatalf("generic fallback after = %q", cs.Files[0].After)
	}
	// Missing included endpoint file is reported.
	if err := os.Remove(f.outPath); err != nil {
		t.Fatal(err)
	}
	wantErrContains(t, f.planErr(Edit{Selector: "endpoint.null.x", Value: 1}), "is missing")
	f.resetFiles()
}

func TestEndpointAddAndRemove(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// Invalid specs and paths are rejected.
	wantExit(t, f.planErr(Edit{Op: OpAddEndpoint, Name: ""}), ExitUsage)
	wantErrContains(t, f.planErr(Edit{Op: OpAddEndpoint, Name: "x", Endpoint: &EndpointSpec{ID: "x", Kind: "null"}}), "path is required")
	for _, badID := range []string{"auto", "-bad", "has space", "a/b"} {
		err := f.planErr(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: badID, Kind: "null"}, Path: filepath.Join(f.paths.ConfigDir(), "x.toml")})
		wantErrContains(t, err, "invalid endpoint id")
	}
	wantErrContains(t, f.planErr(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: "x", Kind: ""}, Path: filepath.Join(f.paths.ConfigDir(), "x.toml")}), "kind is required")
	wantErrContains(t, f.planErr(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: "null", Kind: "null"}, Path: filepath.Join(f.paths.ConfigDir(), "dup.toml")}), "already exists")
	wantErrContains(t, f.planErr(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: "other", Kind: "null"}, Path: f.outPath}), "already included")
	wantErrContains(t, f.planErr(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: "x", Kind: "null", Extra: map[string]any{"endpoint": "x"}}, Path: filepath.Join(f.paths.ConfigDir(), "x.toml")}), "conflicts with the endpoint envelope")

	// Rendering and include insertion, mode 0600, sorted extra keys.
	newPath := filepath.Join(f.paths.ConfigDir(), "endpoint-gamma.toml")
	cs := f.plan(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{
		ID: "gamma", Kind: "null", Extra: map[string]any{"z_key": int64(1), "a_key": "hello"},
	}, Path: newPath})
	if !cs.RestartRequired {
		t.Fatal("add endpoint did not request restart")
	}
	fc := findChange(cs, newPath)
	if fc == nil || fc.Existed || fc.Mode != 0o600 || fc.WriteMode != 0o600 || !fc.AfterExists {
		t.Fatalf("new endpoint change = %+v", fc)
	}
	wantFile := "# created by `voicego ctl endpoint add gamma --kind null`\n" +
		"endpoint = \"gamma\"\nname = \"null\"\na_key = \"hello\"\nz_key = 1\n"
	if string(fc.After) != wantFile {
		t.Fatalf("new endpoint file = %q", fc.After)
	}
	rootChange := findChange(cs, f.rootPath)
	if rootChange == nil || !strings.Contains(string(rootChange.After), tomlspan.FormatString(newPath)) {
		t.Fatalf("root include change = %+v", rootChange)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("apply add endpoint: %v", err)
	}
	if got := string(testRead(t, newPath)); got != wantFile {
		t.Fatalf("on-disk endpoint = %q", got)
	}
	if fileMode(t, newPath) != 0o600 {
		t.Fatalf("new endpoint mode = %04o", fileMode(t, newPath))
	}
	list, err := f.svc.ListEndpoints(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("endpoints after add: %+v, %v", list, err)
	}
	if list[0].ID != "gamma" && list[1].ID != "gamma" {
		t.Fatalf("gamma not listed: %+v", list)
	}
	gammaInfo, _ := f.svc.ShowEndpoint(ctx, "gamma")
	if gammaInfo == nil || gammaInfo.Kind != "null" || gammaInfo.DefaultOutputModule || gammaInfo.Keys["a_key"] != "hello" {
		t.Fatalf("gamma info = %+v", gammaInfo)
	}

	// Existing unreferenced file needs --force; template validation errors.
	foreign := filepath.Join(f.paths.ConfigDir(), "foreign.toml")
	testWrite(t, foreign, []byte("old = 1\n"), 0o600)
	wantErrContains(t, f.planErr(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: "foreign1", Kind: "null"}, Path: foreign}), "pass --force")
	cs = f.plan(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: "foreign1", Kind: "null"}, Path: foreign, Force: true})
	if fc := findChange(cs, foreign); fc == nil || !fc.Existed {
		t.Fatalf("force replace change = %+v", fc)
	}
	wantErrContains(t, f.planErr(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: "t1", Kind: "null", Template: "endpoint = \"other\"\nname = \"null\"\n"}, Path: filepath.Join(f.paths.ConfigDir(), "t1.toml")}), "does not match")
	wantErrContains(t, f.planErr(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: "t1", Kind: "null", Template: "endpoint = \"t1\"\nname = \"alsa\"\n"}, Path: filepath.Join(f.paths.ConfigDir(), "t1.toml")}), "does not match")
	tmplPath := filepath.Join(f.paths.ConfigDir(), "endpoint-t1.toml")
	tmpl := "endpoint = \"t1\"\nname = \"pipewire\"\ntarget = \"speakers\"\n"
	cs = f.plan(Edit{Op: OpAddEndpoint, Endpoint: &EndpointSpec{ID: "t1", Kind: "pipewire", Template: tmpl}, Path: tmplPath})
	if fc := findChange(cs, tmplPath); fc == nil || string(fc.After) != tmpl {
		t.Fatalf("template endpoint = %+v", fc)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("apply template endpoint: %v", err)
	}

	// Removing the default endpoint requires --force-default pointing elsewhere.
	wantErrContains(t, f.planErr(Edit{Op: OpRemoveEndpoint, Name: "null"}), "is the default output_module")
	wantErrContains(t, f.planErr(Edit{Op: OpRemoveEndpoint, Name: "null", ForceDefault: "null"}), "must differ")
	cs = f.plan(Edit{Op: OpRemoveEndpoint, Name: "null", ForceDefault: "gamma"})
	if !cs.RestartRequired {
		t.Fatal("remove endpoint did not request restart")
	}
	rootChange = findChange(cs, f.rootPath)
	if rootChange == nil || strings.Contains(string(rootChange.After), "output-null.toml") ||
		!strings.Contains(string(rootChange.After), `output_module = "gamma"`) {
		t.Fatalf("root after remove default = %+v", rootChange)
	}
	if !strings.Contains(strings.Join(cs.Summary, "\n"), "set defaults.output_module") {
		t.Fatalf("summaries = %+v", cs.Summary)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("apply remove default: %v", err)
	}
	list, _ = f.svc.ListEndpoints(ctx)
	if len(list) != 2 {
		t.Fatalf("endpoints after remove default: %+v", list)
	}
	foundGamma := false
	for _, info := range list {
		if info.ID == "gamma" && info.DefaultOutputModule {
			foundGamma = true
		}
	}
	if !foundGamma {
		t.Fatalf("gamma not default after remove default: %+v", list)
	}

	// Removing the non-default endpoint with --delete-file removes its file.
	cs = f.plan(Edit{Op: OpRemoveEndpoint, Name: "gamma", DeleteFile: true, ForceDefault: "t1"})
	if fc := findChange(cs, newPath); fc == nil || !fc.Delete || !fc.Existed {
		t.Fatalf("delete endpoint change = %+v", fc)
	}
	if _, err := f.svc.Apply(ctx, cs, ApplyOptions{}); err != nil {
		t.Fatalf("apply remove with delete: %v", err)
	}
	if exists(newPath) {
		t.Fatal("endpoint file was not deleted")
	}
	wantErrContains(t, f.planErr(Edit{Op: OpRemoveEndpoint, Name: "gamma"}), "unknown endpoint id")
	wantErrContains(t, f.planErr(Edit{Op: OpRemoveEndpoint, Name: "null"}), "unknown endpoint id")
	list, _ = f.svc.ListEndpoints(ctx)
	if len(list) != 1 || list[0].ID != "t1" || !list[0].DefaultOutputModule {
		t.Fatalf("endpoints after remove gamma: %+v", list)
	}

	// Removing the last include is refused.
	f2 := newTestFixture(t)
	wantErrContains(t, f2.planErr(Edit{Op: OpRemoveEndpoint, Name: "null", ForceDefault: "x"}), "cannot remove the last output include")
}

func TestEffectiveEnginesMatchesLoaderDropInValidation(t *testing.T) {
	f := newTestFixture(t)
	dir := f.paths.EngineDirs()[0]
	testMkdir(t, dir, 0o700)

	// A malformed drop-in must be reported (matching config.Load) instead of
	// being silently skipped by the planner.
	bad := filepath.Join(dir, "broken.toml")
	testWrite(t, bad, []byte("not valid toml [[["), 0o600)
	err := f.planErr(Edit{Selector: "engine.alpha.voice", Value: "fr"})
	wantExit(t, err, ExitValidation)
	if !strings.Contains(err.Error(), "broken.toml") {
		t.Fatalf("malformed drop-in error does not name file: %v", err)
	}
	if rerr := os.Remove(bad); rerr != nil {
		t.Fatalf("remove malformed drop-in: %v", rerr)
	}

	// A symlinked drop-in is rejected by the loader and must not be followed
	// by the planner either.
	target := filepath.Join(f.base, "outside-beta.toml")
	testWrite(t, target, []byte("[[engines.engine]]\nname = \"beta\"\n"), 0o600)
	link := filepath.Join(dir, "beta.toml")
	if lerr := os.Symlink(target, link); lerr != nil {
		t.Fatalf("symlink drop-in: %v", lerr)
	}
	err = f.planErr(Edit{Selector: "engine.alpha.voice", Value: "fr"})
	wantExit(t, err, ExitValidation)
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink drop-in error = %v", err)
	}
	if rerr := os.Remove(link); rerr != nil {
		t.Fatalf("remove symlink: %v", rerr)
	}

	// A valid drop-in still resolves, and planner root edits are observed by
	// effectiveEngines without touching disk first.
	betaCfg := filepath.Join(f.paths.EngineConfigDir(), "beta.toml")
	testWrite(t, betaCfg, []byte("voice = \"de\"\n"), 0o600)
	good := "[[engines.engine]]\nname = \"beta\"\nconfig = " + tomlspan.FormatString(betaCfg) + "\n"
	testWrite(t, filepath.Join(dir, "beta.toml"), []byte(good), 0o600)
	cs, perr := f.svc.Plan(t.Context(), []Edit{
		{Selector: "engines.engine.beta.config", Value: betaCfg},
	})
	if perr == nil {
		t.Fatalf("root-only selector unexpectedly accepted drop-in beta: %+v", cs)
	}
	cs, perr = f.svc.Plan(t.Context(), []Edit{
		{Selector: "engine.beta.voice", Value: "fr"},
	})
	if perr != nil {
		t.Fatalf("valid drop-in plan: %v", perr)
	}
	if len(cs.Files) != 1 || filepath.Clean(cs.Files[0].LogicalPath) != filepath.Clean(betaCfg) {
		t.Fatalf("drop-in plan files = %+v", cs.Files)
	}
	if _, aerr := f.svc.Apply(t.Context(), cs, ApplyOptions{}); aerr != nil {
		t.Fatalf("apply: %v", aerr)
	}
}
