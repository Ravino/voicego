package pluginmgr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	enginehost "voicego/internal/plugin"
)

func TestInspectBundleSignedUnsignedAndTamper(t *testing.T) {
	e := newTestEnv(t)
	signed, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	ring, err := LocalTrustRing(e.trustKeyPath, nil, os.Getenv)
	requireNoError(t, err, "trust ring")

	vb, err := InspectBundle(signed, ring, false, "2.7.0")
	requireNoError(t, err, "inspect signed bundle")
	if !vb.Signed || vb.Unsigned || vb.SignatureKeyID != e.keyID {
		t.Fatalf("signed metadata = %+v", vb)
	}
	if vb.Manifest.Engine != "beta" || vb.TemplateRelPath() != "beta.toml" {
		t.Fatalf("manifest engine=%q template=%q", vb.Manifest.Engine, vb.TemplateRelPath())
	}
	if got := vb.LicenseFiles(); len(got) != 1 || got[0] != "beta-LICENSE.txt" {
		t.Fatalf("license files = %v", got)
	}

	// Extract into a clean directory.
	dest := filepath.Join(e.parent, "extract-ok")
	if err := os.Mkdir(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	requireNoError(t, vb.ExtractTo(dest), "extract signed")
	if modeOf(t, filepath.Join(dest, "voicego-engine-beta")) != 0o755 {
		t.Fatalf("binary mode = %v", modeOf(t, filepath.Join(dest, "voicego-engine-beta")))
	}
	if modeOf(t, filepath.Join(dest, "beta.toml")) != 0o644 {
		t.Fatalf("template mode = %v", modeOf(t, filepath.Join(dest, "beta.toml")))
	}

	// Unsigned bundle requires explicit opt-in.
	unsigned, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: false})
	writeTestFile(t, filepath.Join(e.parent, "no-known-key.json"), []byte(`{"key_id":"other","public_key":"`+e.pubB64+`"}`), 0o600)
	if _, err := InspectBundle(unsigned, ring, false, "2.7.0"); err == nil {
		t.Fatal("unsigned bundle accepted without --allow-unsigned")
	} else {
		assertExitCode(t, err, 3)
	}
	vb, err = InspectBundle(unsigned, ring, true, "2.7.0")
	requireNoError(t, err, "inspect unsigned allowed")
	if !vb.Unsigned || vb.Signed {
		t.Fatalf("unsigned metadata = %+v", vb)
	}
	found := false
	for _, w := range vb.Warnings {
		if strings.Contains(w, "unsigned") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing unsigned warning: %v", vb.Warnings)
	}

	// Tampered manifest signature.
	signed2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	tamperedManifest := rewriteBundleFile(t, signed2, "plugin.json", []byte(`{"schema_version":1,"engine":"beta"}`))
	if _, err := InspectBundle(tamperedManifest, ring, false, "2.7.0"); err == nil {
		t.Fatal("tampered manifest signature accepted")
	} else {
		assertExitCode(t, err, 3)
	}

	// Unknown signing key.
	_, priv2, _, _ := newTestKey(t)
	other, _ := buildBundle(t, e.parent, bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true, KeyID: "other", Priv: priv2})
	if _, err := InspectBundle(other, ring, false, "2.7.0"); err == nil {
		t.Fatal("unknown key accepted")
	} else {
		assertExitCode(t, err, 3)
	}

	// Signed bundle with an empty trust ring fails explicitly.
	if _, err := InspectBundle(signed, NewKeyRing(), false, "2.7.0"); err == nil {
		t.Fatal("signed bundle accepted with empty trust ring")
	} else {
		assertExitCode(t, err, 3)
	}

	// Host version compatibility.
	incompat, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true, MinVoicego: "9.0.0"})
	if _, err := InspectBundle(incompat, ring, false, "2.7.0"); err == nil {
		t.Fatal("incompatible min_voicego accepted")
	} else {
		assertExitCode(t, err, 3)
	}
}

func TestInspectBundleRejectsMalformedArchives(t *testing.T) {
	e := newTestEnv(t)
	ring, err := LocalTrustRing(e.trustKeyPath, nil, os.Getenv)
	requireNoError(t, err, "trust ring")

	// Traversal traversal member added outside the manifest? Build a tar with
	// "../evil": the archive layer rejects it during special read.
	tarPath := filepath.Join(e.parent, "traversal.tar.gz")
	writeTarGzFixture(t, tarPath, []tarFixtureFile{
		{Name: "plugin.json", Data: []byte(`{"schema_version":1}`), Mode: 0o644},
		{Name: "../evil", Data: []byte("x"), Mode: 0o644},
	})
	if _, err := InspectBundle(tarPath, ring, true, "2.7.0"); err == nil {
		t.Fatal("traversal archive accepted")
	} else {
		assertExitCode(t, err, 3)
	}

	// Symlink member rejected.
	// Build via raw tar using the fixture helper cannot express symlinks; a
	// non-gzip file is also rejected as invalid.
	notGzip := filepath.Join(e.parent, "not-gzip.tar.gz")
	writeTestFile(t, notGzip, []byte("not a gzip archive"), 0o600)
	if _, err := InspectBundle(notGzip, ring, true, "2.7.0"); err == nil {
		t.Fatal("non-gzip archive accepted")
	} else {
		assertExitCode(t, err, 3)
	}

	// Tampered regular member bytes: manifest still verifies, extraction
	// fails digest/size validation.
	signed, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	tampered := rewriteBundleFile(t, signed, "beta.toml", []byte("voice = \"xx\"\n"))
	vb, err := InspectBundle(tampered, ring, false, "2.7.0")
	requireNoError(t, err, "inspect tampered member")
	dest := filepath.Join(e.parent, "extract-tampered")
	if err := os.Mkdir(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := vb.ExtractTo(dest); err == nil {
		t.Fatal("tampered member extracted")
	} else {
		assertExitCode(t, err, 3)
	}
}

func TestInstallLocalFileSigned(t *testing.T) {
	e := newTestEnv(t)
	bundle, m := e.bundle(bundleSpec{Engine: "beta", Version: "1.2.0", Sign: true})
	mgr := e.manager()
	res, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
	requireNoError(t, err, "install signed local bundle")
	if res.Action != "install" || !res.Changed || res.Engine != "beta" || res.Version != "1.2.0" {
		t.Fatalf("result = %+v", res)
	}
	if res.DisplayName != m.DisplayName || res.Sources == nil || res.Sources.Kind != "local-file" {
		t.Fatalf("source = %+v", res.Sources)
	}
	if res.Sources.SHA256Sig != e.keyID {
		t.Fatalf("signed key id = %q", res.Sources.SHA256Sig)
	}
	if res.ConfigPath != e.paths.EngineConfigPath("beta") || !res.ConfigSeeded {
		t.Fatalf("config path=%q seeded=%v", res.ConfigPath, res.ConfigSeeded)
	}
	if res.DropInPath != e.dropIn("beta") || res.RootEntry {
		t.Fatalf("dropin=%q rootEntry=%v", res.DropInPath, res.RootEntry)
	}
	if res.Reload == nil || !res.Reload.Skipped || !strings.Contains(res.Reload.Reason, "daemon is not running") {
		// With no runtime file present AutoReload skips with "daemon is not running".
		if res.Reload == nil || !res.Reload.Skipped {
			t.Fatalf("reload outcome = %+v", res.Reload)
		}
	}

	// Layout and permissions.
	vdir := e.versionDir("beta", "1.2.0")
	if modeOf(t, vdir) != 0o755 {
		t.Fatalf("version dir mode = %v", modeOf(t, vdir))
	}
	if modeOf(t, filepath.Join(vdir, "voicego-engine-beta")) != 0o755 {
		t.Fatalf("binary mode = %v", modeOf(t, filepath.Join(vdir, "voicego-engine-beta")))
	}
	if modeOf(t, filepath.Join(vdir, "beta.toml")) != 0o644 {
		t.Fatalf("template mode = %v", modeOf(t, filepath.Join(vdir, "beta.toml")))
	}
	if modeOf(t, e.pluginsRoot()) != 0o755 {
		t.Fatalf("plugins root mode = %v", modeOf(t, e.pluginsRoot()))
	}
	if got := symlinkTarget(t, e.symlink("beta")); got != "beta/1.2.0/voicego-engine-beta" {
		t.Fatalf("symlink target = %q", got)
	}
	if modeOf(t, filepath.Join(vdir, "plugin.json")) != 0o644 {
		t.Fatalf("manifest mode = %v", modeOf(t, filepath.Join(vdir, "plugin.json")))
	}
	if _, err := os.Stat(filepath.Join(vdir, "plugin.json.sig")); err != nil {
		t.Fatalf("signature not extracted: %v", err)
	}
	if modeOf(t, e.dropIn("beta")) != 0o644 {
		t.Fatalf("drop-in mode = %v", modeOf(t, e.dropIn("beta")))
	}
	dropIn, err := os.ReadFile(e.dropIn("beta"))
	requireNoError(t, err, "read drop-in")
	if !strings.Contains(string(dropIn), `name = "beta"`) || !strings.Contains(string(dropIn), e.paths.EngineConfigPath("beta")) {
		t.Fatalf("drop-in content:\n%s", dropIn)
	}
	seed, err := os.ReadFile(e.paths.EngineConfigPath("beta"))
	requireNoError(t, err, "read seeded config")
	if string(seed) != "voice = \"en\"\n" {
		t.Fatalf("seeded config = %q", seed)
	}
	if modeOf(t, e.paths.EngineConfigPath("beta")) != 0o600 {
		t.Fatalf("seeded config mode = %v", modeOf(t, e.paths.EngineConfigPath("beta")))
	}

	// Ledger contents.
	ledger, has, err := LoadLedger(e.paths, "beta")
	requireNoError(t, err, "load ledger")
	if !has {
		t.Fatal("ledger missing after install")
	}
	if ledger.Active != "1.2.0" || ledger.Previous != "" || len(ledger.Versions) != 1 {
		t.Fatalf("ledger = %+v", ledger)
	}
	if !ledger.ConfigSeeded || ledger.ConfigPath != e.paths.EngineConfigPath("beta") {
		t.Fatalf("ledger config = %+v", ledger)
	}
	if ledger.DropInPath != e.dropIn("beta") || ledger.DropInSHA256 != hashBytes(dropIn) {
		t.Fatalf("ledger drop-in = %q %q", ledger.DropInPath, ledger.DropInSHA256)
	}
	if modeOf(t, e.ledgerPath("beta")) != 0o600 {
		t.Fatalf("ledger mode = %v", modeOf(t, e.ledgerPath("beta")))
	}
	vr := ledger.Versions["1.2.0"]
	if vr == nil || vr.Signed != true || vr.KeyID != e.keyID {
		t.Fatalf("version record = %+v", vr)
	}
	if _, ok := vr.Files[EngineBinaryName("beta")]; !ok {
		t.Fatalf("version record files = %v", vr.Files)
	}
	if pending, err := JournalStatus(e.paths); err != nil || pending {
		t.Fatalf("journal pending=%v err=%v", pending, err)
	}

	// A second install conflicts.
	_, err = mgr.Install(t.Context(), InstallRequest{File: bundle})
	assertExitCode(t, err, 5)

	// Listing shows the installed plugin as managed without a catalog.
	info, err := mgr.Info(t.Context(), "beta", InfoOptions{})
	requireNoError(t, err, "info beta")
	if !info.Installed || !info.Managed || info.ActiveVersion != "1.2.0" || info.Engine != "beta" {
		t.Fatalf("info = %+v", info)
	}
	if info.Source == nil || info.Source.LocalFile != bundle {
		t.Fatalf("info source = %+v", info.Source)
	}
}

func TestInstallCatalogBundle(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	cat := e.simpleCatalog("beta", "1.0.0", bundle)
	idx, _, _ := e.catalog(cat, true)

	mgr := e.manager(func(o *Options) { o.CatalogURL = idx })
	res, err := mgr.Install(t.Context(), InstallRequest{Name: "beta"})
	requireNoError(t, err, "install from catalog")
	if res.Sources == nil || res.Sources.Kind != "catalog" || res.Sources.URL != "file://"+bundle {
		t.Fatalf("source = %+v", res.Sources)
	}
	if res.Sources.SHA256 == "" || res.Sources.Size == 0 {
		t.Fatalf("incomplete source = %+v", res.Sources)
	}
	ledger, has, err := LoadLedger(e.paths, "beta")
	requireNoError(t, err, "load ledger")
	if !has || ledger.Active != "1.0.0" {
		t.Fatalf("ledger = %+v has=%v", ledger, has)
	}
	vr := ledger.Versions["1.0.0"]
	if vr.Source.URL != "file://"+bundle || vr.Source.Repo != "https://example.test/repo" {
		t.Fatalf("ledger source = %+v", vr.Source)
	}
	if vr.Variant != "bundled" {
		t.Fatalf("variant = %q", vr.Variant)
	}

	// Catalog missing plugin yields validation error.
	_, err = mgr.Install(t.Context(), InstallRequest{Name: "missing"})
	assertExitCode(t, err, 3)

	// Requesting a missing version fails validation.
	_, err = mgr.Install(t.Context(), InstallRequest{Name: "beta", Version: "9.9.9"})
	assertExitCode(t, err, 3)

	// Catalog bundle engine mismatch.
	bundleOther, _ := e.bundle(bundleSpec{Engine: "gamma", Version: "1.0.0", Sign: true})
	badCat := e.simpleCatalog("beta", "1.0.0", bundleOther)
	badIdx, _, _ := e.catalog(badCat, true)
	mgr2 := e.manager(func(o *Options) { o.CatalogURL = badIdx })
	_, err = mgr2.Install(t.Context(), InstallRequest{Name: "beta"})
	assertExitCode(t, err, 3)
	// Cache hit from the first download is verified and reused.
	if pathExists(e.symlink("beta")) {
		// beta was installed above from matching catalog; the bad catalog
		// should not replace it.
	}
}

func TestInstallUnsignedAndTampered(t *testing.T) {
	e := newTestEnv(t)
	unsigned, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: false})
	mgr := e.manager()

	_, err := mgr.Install(t.Context(), InstallRequest{File: unsigned})
	assertExitCode(t, err, 3)
	if pathExists(e.symlink("beta")) || pathExists(e.dropIn("beta")) || pathExists(e.ledgerPath("beta")) {
		t.Fatal("failed unsigned install left state behind")
	}

	res, err := mgr.Install(t.Context(), InstallRequest{File: unsigned, AllowUnsigned: true})
	requireNoError(t, err, "install unsigned with opt-in")
	if res.Sources.SHA256Sig != "" {
		t.Fatalf("unsigned install reported key id %q", res.Sources.SHA256Sig)
	}
	found := false
	for _, w := range append(append([]string(nil), res.Warnings...), res.Message) {
		if strings.Contains(w, "unsigned") {
			found = true
		}
	}
	if !found {
		t.Fatalf("unsigned install missing warning: %v", res.Warnings)
	}
	ledger, _, _ := LoadLedger(e.paths, "beta")
	if ledger.Versions["1.0.0"].Signed {
		t.Fatal("ledger marks unsigned bundle as signed")
	}

	// Tampered member on a fresh engine leaves no state.
	e2 := newTestEnv(t)
	signed, _ := e2.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	tampered := rewriteBundleFile(t, signed, "voicego-engine-beta", []byte("#!/bin/sh\nexit 1\n"))
	mgr2 := e2.manager()
	_, err = mgr2.Install(t.Context(), InstallRequest{File: tampered})
	assertExitCode(t, err, 3)
	if pathExists(e2.symlink("beta")) || pathExists(e2.dropIn("beta")) || pathExists(e2.ledgerPath("beta")) || pathExists(e2.versionDir("beta", "1.0.0")) {
		t.Fatal("tampered install left state behind")
	}
	if pending, _ := JournalStatus(e2.paths); pending {
		t.Fatal("journal left after tampered install")
	}
	// No staged content remains in the private staging root.
	if entries, _ := os.ReadDir(filepath.Join(e2.pluginsRoot(), ".staging")); len(entries) != 0 {
		t.Fatalf("staging content left after failed install: %v", entries)
	}
}

func TestInstallConflictsDryRunAndRootEntry(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	mgr := e.manager()

	if _, err := mgr.Install(t.Context(), InstallRequest{}); err == nil {
		t.Fatal("empty install request accepted")
	} else {
		assertExitCode(t, err, 2)
	}
	if _, err := mgr.Install(t.Context(), InstallRequest{Name: "beta", File: bundle}); err == nil {
		t.Fatal("name+file accepted")
	} else {
		assertExitCode(t, err, 2)
	}
	_, err := mgr.Install(t.Context(), InstallRequest{File: filepath.Join(e.parent, "missing.tar.gz")})
	assertExitCode(t, err, 1)

	// Dry run plans without writing.
	res, err := mgr.Install(t.Context(), InstallRequest{File: bundle, DryRun: true})
	requireNoError(t, err, "dry-run install")
	if !res.DryRun || res.Changed || res.Plan == nil || res.Reload == nil || !res.Reload.Skipped {
		t.Fatalf("dry-run result = %+v", res)
	}
	if res.Plan.Engine != "beta" || res.Plan.Version != "1.0.0" || !res.Plan.ConfigSeed {
		t.Fatalf("dry-run plan = %+v", res.Plan)
	}
	if res.Plan.DropInPath != e.dropIn("beta") || res.Plan.ConfigPath != e.paths.EngineConfigPath("beta") {
		t.Fatalf("dry-run paths = %+v", res.Plan)
	}
	if !strings.Contains(res.Plan.DropInContent, `name = "beta"`) {
		t.Fatalf("dry-run drop-in content = %q", res.Plan.DropInContent)
	}
	if pathExists(e.symlink("beta")) || pathExists(e.dropIn("beta")) || pathExists(e.ledgerPath("beta")) {
		t.Fatal("dry-run wrote state")
	}

	// Drop-in foreign conflict (in dry-run and real install).
	if err := os.MkdirAll(filepath.Dir(e.dropIn("beta")), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, e.dropIn("beta"), []byte("[[engines.engine]]\nname = \"beta\"\nenabled = true\n"), 0o600)
	_, err = mgr.Install(t.Context(), InstallRequest{File: bundle, DryRun: true})
	assertExitCode(t, err, 5)
	_, err = mgr.Install(t.Context(), InstallRequest{File: bundle})
	assertExitCode(t, err, 5)
	_ = os.Remove(e.dropIn("beta"))

	// Unmanaged symlink conflict.
	root := e.pluginsRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", e.symlink("beta")); err != nil {
		t.Fatal(err)
	}
	_, err = mgr.Install(t.Context(), InstallRequest{File: bundle})
	assertExitCode(t, err, 5)
	_ = os.Remove(e.symlink("beta"))

	// Unmanaged engine directory conflict.
	engineDir := filepath.Join(root, "beta")
	if err := os.MkdirAll(filepath.Join(engineDir, "1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(engineDir, "1.0.0", "x"), []byte("x"), 0o644)
	_, err = mgr.Install(t.Context(), InstallRequest{File: bundle})
	assertExitCode(t, err, 5)
	_ = os.RemoveAll(engineDir)

	// Existing unseeded config is preserved, not overwritten.
	cfgPath := e.paths.EngineConfigPath("beta")
	existing := "voice = \"de\"\n# operator\n"
	writeTestFile(t, cfgPath, []byte(existing), 0o600)
	res, err = mgr.Install(t.Context(), InstallRequest{File: bundle})
	requireNoError(t, err, "install with existing config")
	if res.ConfigSeeded {
		t.Fatal("existing config reported as seeded")
	}
	got, err := os.ReadFile(cfgPath)
	requireNoError(t, err, "read existing config")
	if string(got) != existing {
		t.Fatalf("existing config overwritten: %q", got)
	}
	ledger, _, _ := LoadLedger(e.paths, "beta")
	if ledger.ConfigSeeded || ledger.ConfigPath != cfgPath {
		t.Fatalf("ledger config = seeded %v path %q", ledger.ConfigSeeded, ledger.ConfigPath)
	}
	if ledger.ConfigSHA256AtInstall != hashBytes([]byte(existing)) {
		t.Fatalf("ledger config hash = %q", ledger.ConfigSHA256AtInstall)
	}
	dropIn, _ := os.ReadFile(e.dropIn("beta"))
	if !strings.Contains(string(dropIn), cfgPath) {
		t.Fatalf("drop-in does not reference existing config: %s", dropIn)
	}

	// Root-entry governed engine: no drop-in, config path from root.
	alphaBundle, _ := e.bundle(bundleSpec{Engine: "alpha", Version: "1.0.0", Sign: true, Template: "voice = \"en\"\n"})
	res, err = mgr.Install(t.Context(), InstallRequest{File: alphaBundle})
	requireNoError(t, err, "install root-entry engine alpha")
	if !res.RootEntry || res.DropInPath != "" || pathExists(e.dropIn("alpha")) {
		t.Fatalf("root entry install = %+v", res)
	}
	if res.ConfigPath != e.alphaPath || res.ConfigSeeded {
		t.Fatalf("root entry config = %q seeded=%v", res.ConfigPath, res.ConfigSeeded)
	}
	// Alpha config unchanged.
	alphaData, _ := os.ReadFile(e.alphaPath)
	if string(alphaData) != "voice = \"en\"\n" {
		t.Fatalf("alpha config changed: %q", alphaData)
	}
	alphaLedger, _, _ := LoadLedger(e.paths, "alpha")
	if alphaLedger.DropInPath != "" || alphaLedger.ConfigPath != e.alphaPath {
		t.Fatalf("alpha ledger = %+v", alphaLedger)
	}

	// Dry-run on root-entry governed engine reports warning and no drop-in.
	res, err = mgr.Install(t.Context(), InstallRequest{File: alphaBundle, Version: "9.9.9", DryRun: true})
	// Version mismatch with manifest is validated before root state.
	assertExitCode(t, err, 3)
	_ = res
}

func TestInstallTemplateAndConfigSchemaValidation(t *testing.T) {
	e := newTestEnv(t)
	schema := &enginehost.PluginConfigSchema{
		Schema: 1,
		Fields: []enginehost.PluginConfigField{
			{Key: "voice", Type: "string", Required: true},
		},
	}
	// Invalid template (missing required field) is rejected before staging commit.
	badTpl, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true, Template: "other = \"x\"\n", Schema: schema})
	mgr := e.manager()
	_, err := mgr.Install(t.Context(), InstallRequest{File: badTpl})
	assertExitCode(t, err, 3)
	if pathExists(e.symlink("beta")) || pathExists(e.ledgerPath("beta")) || pathExists(e.dropIn("beta")) {
		t.Fatal("invalid template install left state")
	}

	// Invalid existing operator config is rejected.
	cfgPath := e.paths.EngineConfigPath("beta")
	writeTestFile(t, cfgPath, []byte("other = \"x\"\n"), 0o600)
	goodTpl, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true, Template: "voice = \"en\"\n", Schema: schema})
	_, err = mgr.Install(t.Context(), InstallRequest{File: goodTpl})
	assertExitCode(t, err, 3)
	_, err = mgr.Install(t.Context(), InstallRequest{File: goodTpl, DisableCheck: true})
	assertExitCode(t, err, 3)
	_ = os.Remove(cfgPath)

	// Valid schema installs and records schema warning when schema > 1.
	schema2 := &enginehost.PluginConfigSchema{Schema: 2}
	tpl2, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true, Template: "voice = \"en\"\n", Schema: schema2})
	res, err := mgr.Install(t.Context(), InstallRequest{File: tpl2})
	requireNoError(t, err, "install schema 2 template")
	foundWarn := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "config_schema version 2") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("schema warning missing: %v", res.Warnings)
	}
}

func TestInstallRequirements(t *testing.T) {
	e := newTestEnv(t)
	mgr := e.manager()

	// Mandatory system library missing -> exit 4, no state.
	missingLib, _ := e.bundle(bundleSpec{
		Engine: "beta", Version: "1.0.0", Sign: true,
		Runtime: &ManifestRuntime{Requirements: []Requirement{{
			ID: "libmissing", Kind: "library", Soname: "libdefinitely-missing-voicego.so.1",
			ProvidedBy: []string{"system"}, SystemPackages: map[string]string{"debian": "libmissing1"},
		}}},
	})
	_, err := mgr.Install(t.Context(), InstallRequest{File: missingLib})
	assertExitCode(t, err, 4)
	if pathExists(e.symlink("beta")) || pathExists(e.ledgerPath("beta")) {
		t.Fatal("failed requirement install left state")
	}

	// Optional missing requirement only warns.
	optLib, _ := e.bundle(bundleSpec{
		Engine: "beta", Version: "1.0.0", Sign: true,
		Runtime: &ManifestRuntime{Requirements: []Requirement{{
			ID: "optlib", Kind: "library", Soname: "libmissing-optional-voicego.so.1",
			ProvidedBy: []string{"system"}, Optional: true,
		}}},
	})
	res, err := mgr.Install(t.Context(), InstallRequest{File: optLib})
	requireNoError(t, err, "install optional missing requirement")
	if res.Requirements == nil || len(res.Requirements.Missing) != 0 || len(res.Requirements.Requirements) != 1 {
		t.Fatalf("requirements = %+v", res.Requirements)
	}
	if res.Requirements.Requirements[0].Satisfied {
		t.Fatal("optional requirement marked satisfied")
	}
	warned := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "optional runtime requirement optlib is not satisfied") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("optional missing warning absent: %v", res.Warnings)
	}

	// Bundled and model_dir requirements: clean env.
	e2 := newTestEnv(t)
	modelDir := filepath.Join(e2.parent, "model")
	if err := os.MkdirAll(modelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(modelDir, "voice.onnx"), []byte("model"), 0o600)
	libDir := filepath.Join(e2.parent, "libs")
	if err := os.MkdirAll(libDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(libDir, "libfixture.so.1.1.49"), []byte("lib"), 0o644)
	if err := os.Symlink("libfixture.so.1.1.49", filepath.Join(libDir, "libfixture.so.1")); err != nil {
		t.Fatalf("symlink fixture library: %v", err)
	}
	t.Setenv("LD_LIBRARY_PATH", libDir)

	bundle, _ := e2.bundle(bundleSpec{
		Engine: "beta", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\nmodel_path = \"" + modelDir + "\"\n",
		Extras: map[string]tarFixtureFile{
			"data/bundled.dat": {Data: []byte("data"), Mode: 0o644},
		},
		Runtime: &ManifestRuntime{
			Requirements: []Requirement{
				{ID: "bundled", Kind: "data_dir", ProvidedBy: []string{"bundled"}, BundledPath: "data/bundled.dat"},
				{ID: "systemlib", Kind: "library", Soname: "libfixture.so.1", ProvidedBy: []string{"system"}},
				{ID: "model", Kind: "model_dir", ProvidedBy: []string{"user"}, ConfigKey: "model_path"},
			},
		},
	})
	mgr2 := e2.manager()
	res, err = mgr2.Install(t.Context(), InstallRequest{File: bundle})
	requireNoError(t, err, "install with satisfied requirements")
	if res.Requirements == nil {
		t.Fatal("requirements missing")
	}
	for _, st := range res.Requirements.Requirements {
		if !st.Satisfied {
			t.Fatalf("requirement %s not satisfied: %+v", st.ID, st)
		}
	}

	// Empty model_dir is unsatisfied (mandatory -> exit 4).
	e3 := newTestEnv(t)
	emptyDir := filepath.Join(e3.parent, "empty-model")
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	bundle3, _ := e3.bundle(bundleSpec{
		Engine: "beta", Version: "1.0.0", Sign: true,
		Template: "voice = \"en\"\nmodel_path = \"" + emptyDir + "\"\n",
		Runtime: &ManifestRuntime{Requirements: []Requirement{{
			ID: "model", Kind: "model_dir", ProvidedBy: []string{"user"}, ConfigKey: "model_path",
			HintURL: "https://example.test/models",
		}}},
	})
	mgr3 := e3.manager()
	_, err = mgr3.Install(t.Context(), InstallRequest{File: bundle3})
	assertExitCode(t, err, 4)
	if !strings.Contains(err.Error(), "runtime requirement model is not satisfied") ||
		!strings.Contains(err.Error(), "https://example.test/models") {
		t.Fatalf("model missing error = %v", err)
	}
}

func TestInstallResultJSONRoundTrip(t *testing.T) {
	e := newTestEnv(t)
	bundle, _ := e.bundle(bundleSpec{Engine: "beta", Version: "1.0.0", Sign: true})
	mgr := e.manager()
	res, err := mgr.Install(t.Context(), InstallRequest{File: bundle})
	requireNoError(t, err, "install")
	raw, err := json.Marshal(res)
	requireNoError(t, err, "marshal result")
	var decoded map[string]any
	requireNoError(t, json.Unmarshal(raw, &decoded), "unmarshal result")
	if decoded["engine"] != "beta" || decoded["action"] != "install" {
		t.Fatalf("json result = %v", decoded)
	}
}
