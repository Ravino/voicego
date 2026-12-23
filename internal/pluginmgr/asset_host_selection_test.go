package pluginmgr

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/configedit"
	"voicego/internal/hostcompat"
)

func mustHostReq(t *testing.T, raw string) *hostcompat.HostRequirements {
	t.Helper()
	req, err := hostcompat.ParseHostRequirements([]byte(raw))
	if err != nil {
		t.Fatalf("ParseHostRequirements(%s): %v", raw, err)
	}
	return &req
}

func hostSelectionAsset(variant, osName, arch, url string, req *hostcompat.HostRequirements) CatalogAsset {
	return CatalogAsset{
		Variant: variant, OS: osName, Arch: arch, URL: url,
		SHA256: strings.Repeat("a", 64), Size: 10, Format: "tar.gz",
		HostRequirements: req,
	}
}

func TestSelectAssetForHostOldestCompatibleAndDeterministicPriority(t *testing.T) {
	host := hostcompat.HostProfile{
		OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36",
		GLIBCXXMax: "3.4.30", Kernel: "6.6.12",
	}
	oldReq := `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`
	newReq := `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.34"},"glibcxx_max":"3.4.30","kernel_min":"6.1","bundled_libs":["libstdc++.so.6"]}`
	tooNewReq := `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.40"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`
	armReq := `{"os":"linux","arch":"arm64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`
	anyReq := mustHostReq(t, `{"os":"any","arch":"any"}`)

	cv := &CatalogVersion{PluginVersion: "1.0.0", Assets: []CatalogAsset{
		hostSelectionAsset("native-new", "linux", "amd64", "https://example.test/n-new.tar.gz", mustHostReq(t, newReq)),
		hostSelectionAsset("distro-old", "linux", "amd64", "https://example.test/distro.tar.gz", mustHostReq(t, oldReq)),
		hostSelectionAsset("bundled-old", "linux", "amd64", "https://example.test/bundled.tar.gz", mustHostReq(t, oldReq)),
		hostSelectionAsset("native-too-new", "linux", "amd64", "https://example.test/too-new.tar.gz", mustHostReq(t, tooNewReq)),
		hostSelectionAsset("arm-only", "linux", "arm64", "https://example.test/arm.tar.gz", mustHostReq(t, armReq)),
		hostSelectionAsset("req-any", "linux", "amd64", "https://example.test/any.tar.gz", anyReq),
		hostSelectionAsset("req-invalid", "linux", "amd64", "https://example.test/invalid.tar.gz", &hostcompat.HostRequirements{
			OS: "linux", Arch: "amd64",
			Libc: &hostcompat.LibcRequirement{Type: "glibc", MinVersion: "not-a-version"},
		}),
		hostSelectionAsset("req-missing", "linux", "amd64", "https://example.test/missing.tar.gz", nil),
	}}
	chosen, sel, warns, err := SelectAssetForHost(cv, host, "")
	if err != nil {
		t.Fatalf("SelectAssetForHost: %v", err)
	}
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings: %v", warns)
	}
	if chosen.Variant != "bundled-old" {
		t.Fatalf("chosen = %s, want bundled-old (oldest compatible with equal requirements, bundled priority)", chosen.Variant)
	}
	if sel == nil || sel.Chosen == nil || sel.Chosen.Variant != "bundled-old" {
		t.Fatalf("selection = %+v", sel)
	}
	if sel.ChosenID != "bundled-old" {
		t.Fatalf("selection chosen id = %q", sel.ChosenID)
	}
	if len(sel.Rejected) == 0 || !sel.Rejected[0].Selected || sel.Rejected[0].Variant != "bundled-old" {
		t.Fatalf("selection rejections not led by chosen: %+v", sel.Rejected)
	}
	byVariant := map[string]hostcompat.Rejection{}
	for _, r := range sel.Rejected {
		byVariant[r.Variant] = r
	}
	if r := byVariant["distro-old"]; len(r.Unmet) == 0 || !strings.Contains(strings.Join(r.Unmet, ","), "not the oldest compatible") {
		t.Fatalf("distro-old rejection = %+v", r)
	}
	if r := byVariant["native-too-new"]; !strings.Contains(strings.Join(r.Unmet, ","), "libc") {
		t.Fatalf("native-too-new rejection = %+v", r)
	}
	if r := byVariant["arm-only"]; !strings.Contains(strings.Join(r.Unmet, ","), "arch: requires arm64") {
		t.Fatalf("arm-only rejection = %+v", r)
	}
	for _, variant := range []string{"req-any", "req-invalid", "req-missing"} {
		r, ok := byVariant[variant]
		if !ok || len(r.Unmet) == 0 {
			t.Fatalf("%s rejection = %+v", variant, r)
		}
	}
	if r := byVariant["req-missing"]; !strings.Contains(strings.Join(r.Unmet, ","), "host_requirements is missing") {
		t.Fatalf("req-missing rejection = %+v", r)
	}

	// Oldest-compatible ordering precedes variant priority: a native artifact
	// with lower requirements wins even when a bundled artifact is offered.
	olderNative := hostSelectionAsset("native-older", "linux", "amd64", "https://example.test/n-older.tar.gz",
		mustHostReq(t, `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.17"},"glibcxx_max":"3.4.20","kernel_min":"5.4","bundled_libs":[]}`))
	cvOlder := &CatalogVersion{PluginVersion: "1.0.0", Assets: []CatalogAsset{
		hostSelectionAsset("bundled-old", "linux", "amd64", "https://example.test/bundled.tar.gz", mustHostReq(t, oldReq)),
		olderNative,
	}}
	chosen, _, _, err = SelectAssetForHost(cvOlder, host, "")
	if err != nil || chosen == nil || chosen.Variant != "native-older" {
		t.Fatalf("older native selection = %+v, %v", chosen, err)
	}

	// Priority with identical requirements and URL tie-break for duplicate
	// variants in a synthetic catalog.
	sameReq := mustHostReq(t, oldReq)
	priority := &CatalogVersion{Assets: []CatalogAsset{
		hostSelectionAsset("native", "linux", "amd64", "https://example.test/a.tar.gz", sameReq),
		hostSelectionAsset("distro", "linux", "amd64", "https://example.test/a.tar.gz", sameReq),
		hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/a.tar.gz", sameReq),
	}}
	chosen, _, _, err = SelectAssetForHost(priority, host, "")
	if err != nil || chosen == nil || chosen.Variant != "bundled" {
		t.Fatalf("priority selection = %+v, %v", chosen, err)
	}
	urlTie := &CatalogVersion{Assets: []CatalogAsset{
		hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/z.tar.gz", sameReq),
		hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/a.tar.gz", sameReq),
	}}
	chosen, _, _, err = SelectAssetForHost(urlTie, host, "")
	if err != nil || chosen == nil || chosen.URL != "https://example.test/a.tar.gz" {
		t.Fatalf("URL tie-break selection = %+v, %v", chosen, err)
	}

	// Variant override narrows candidates deterministically.
	chosen, _, _, err = SelectAssetForHost(cv, host, "native-new")
	if err != nil || chosen == nil || chosen.Variant != "native-new" {
		t.Fatalf("variant override selection = %+v, %v", chosen, err)
	}
}

func TestSelectAssetForHostFailClosedTypedErrors(t *testing.T) {
	host := hostcompat.HostProfile{
		OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36",
		GLIBCXXMax: "3.4.30", Kernel: "6.6.12",
	}
	req := mustHostReq(t, `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.40"},"glibcxx_max":"3.4.30","kernel_min":"5.10","bundled_libs":[]}`)
	cases := []struct {
		name    string
		asset   CatalogAsset
		wantUnp []string
	}{
		{"glibc unmet", hostSelectionAsset("native", "linux", "amd64", "https://example.test/a.tar.gz", req), []string{"libc"}},
		{"missing host requirements", hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/a.tar.gz", nil), []string{"host_requirements is missing"}},
		{"invalid host requirements", hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/a.tar.gz", &hostcompat.HostRequirements{OS: "windows", Arch: "amd64"}), []string{"invalid host_requirements"}},
		{"arch mismatch", hostSelectionAsset("native", "linux", "arm64", "https://example.test/a.tar.gz", mustHostReq(t, `{"os":"linux","arch":"arm64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`)), []string{"arch: requires arm64"}},
		{"os requirements mismatch", hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/a.tar.gz", mustHostReq(t, `{"os":"linux","arch":"arm64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`)), []string{"does not match asset linux/amd64"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cv := &CatalogVersion{PluginVersion: "1.0.0", Assets: []CatalogAsset{tc.asset}}
			chosen, sel, _, err := SelectAssetForHost(cv, host, "")
			if err == nil || chosen != nil {
				t.Fatalf("got chosen=%+v err=%v, want fail-closed", chosen, err)
			}
			var se *hostcompat.SelectionError
			if !errors.As(err, &se) {
				t.Fatalf("error %v (%T) is not *hostcompat.SelectionError", err, err)
			}
			if !errors.Is(err, hostcompat.ErrNoCompatibleArtifact) {
				t.Fatalf("error %v does not unwrap ErrNoCompatibleArtifact", err)
			}
			if sel == nil || len(sel.Rejected) == 0 {
				t.Fatalf("selection = %+v, error = %v", sel, err)
			}
			joined := ""
			for _, r := range se.Rejected {
				joined += strings.Join(r.Unmet, ",") + ","
			}
			for _, want := range tc.wantUnp {
				if !strings.Contains(joined, want) {
					t.Fatalf("rejections %q missing %q", joined, want)
				}
			}
		})
	}

	// Wrapper maps host selection failures to validation exit code 3.
	cv := &CatalogVersion{Assets: []CatalogAsset{
		hostSelectionAsset("bundled", "linux", "amd64", "https://example.test/a.tar.gz", nil),
	}}
	_, _, err := SelectAsset(cv, "linux", "amd64", "")
	assertExitCode(t, err, configedit.ExitValidation)
}

func TestVerifyStagedVersionAssetRechecksHostAndDigest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bundle.tar.gz")
	data := []byte("staged-bundle")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write staged: %v", err)
	}
	host := hostcompat.HostProfile{
		OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36",
		GLIBCXXMax: "3.4.30", Kernel: "6.6.12",
	}
	req := mustHostReq(t, `{"os":"linux","arch":"amd64","libc":{"type":"glibc","min_version":"2.31"},"glibcxx_max":"3.4.25","kernel_min":"5.10","bundled_libs":[]}`)
	asset := &CatalogAsset{
		Variant: "bundled", OS: "linux", Arch: "amd64", URL: "https://example.test/bundle.tar.gz",
		SHA256: sha256HexBytes(data), Size: int64(len(data)), Format: "tar.gz", HostRequirements: req,
	}
	if err := verifyStagedVersionAsset(host, asset, path); err != nil {
		t.Fatalf("valid staged asset rejected: %v", err)
	}

	// Host changed (older libc) between selection and staging.
	oldHost := host
	oldHost.LibcVersion = "2.28"
	err := verifyStagedVersionAsset(oldHost, asset, path)
	assertExitCode(t, err, configedit.ExitValidation)
	if !errors.Is(err, hostcompat.ErrNoCompatibleArtifact) {
		t.Fatalf("host recheck error %v does not wrap ErrNoCompatibleArtifact", err)
	}
	if !strings.Contains(err.Error(), "re-check host compatibility") {
		t.Fatalf("host recheck error = %v", err)
	}

	// Missing or malformed host requirements fail closed after staging too.
	missing := *asset
	missing.HostRequirements = nil
	assertExitCode(t, verifyStagedVersionAsset(host, &missing, path), configedit.ExitValidation)
	invalid := *asset
	invalid.HostRequirements = &hostcompat.HostRequirements{OS: "windows", Arch: "amd64"}
	assertExitCode(t, verifyStagedVersionAsset(host, &invalid, path), configedit.ExitValidation)

	// Digest and size mismatches fail closed.
	badSum := *asset
	badSum.SHA256 = strings.Repeat("0", 64)
	assertExitCode(t, verifyStagedVersionAsset(host, &badSum, path), configedit.ExitValidation)
	badSize := *asset
	badSize.Size++
	assertExitCode(t, verifyStagedVersionAsset(host, &badSize, path), configedit.ExitValidation)
}

func rawVersionAssetCatalogJSON() map[string]any {
	hostReq := map[string]any{
		"os": "linux", "arch": "amd64",
		"libc":         map[string]any{"type": "glibc", "min_version": "2.31"},
		"glibcxx_max":  "3.4.25",
		"kernel_min":   "5.10",
		"bundled_libs": []any{},
	}
	versionAsset := map[string]any{
		"variant": "bundled", "os": "linux", "arch": "amd64",
		"url": "https://example.test/plugin.tar.gz", "sha256": strings.Repeat("a", 64),
		"size": 1024, "format": "tar.gz", "host_requirements": hostReq,
	}
	desc := map[string]any{
		"id": "voice-ru", "kind": "voices", "asset_version": "1.0.0",
		"requires_plugin": ">=1.0.0 <2.0.0", "min_voicego": "2.7.0",
		"display_name": "Russian voice", "description": "Fixture voice",
		"language": "ru", "voice": "ru-voice", "recommended": true,
		"license": "CC-BY-4.0", "license_url": "https://example.test/license",
		"license_class": "free", "source_url": "https://example.test/source",
		"source_revision": "deadbeef", "build_recipe": "scripts/build_recipe.py",
		"install_path": "voice-ru",
		"artifacts": []any{map[string]any{
			"variant": "data", "os": "any", "arch": "any",
			"url": "https://example.test/voice-ru.tar.gz", "sha256": strings.Repeat("b", 64),
			"size": 2048, "format": "tar.gz",
			"host_requirements": map[string]any{"os": "any", "arch": "any"},
		}},
	}
	return map[string]any{
		"schema_version":           CatalogSchemaVersion,
		"asset_contract_version":   CatalogAssetContractVersion,
		"requires_manifest_schema": CatalogRequiresManifest,
		"generated_at":             "2026-12-23T10:00:00Z",
		"plugins": map[string]any{
			"custom": map[string]any{
				"engine": "custom", "display_name": "Custom", "description": "Custom plugin",
				"versions": map[string]any{
					"1.0.0": map[string]any{
						"plugin_version":  "1.0.0",
						"engine_protocol": map[string]any{"major": ManifestHostMajor, "min_minor": 0},
						"min_voicego":     "2.7.0",
						"license":         "MIT", "license_url": "https://example.test/mit",
						"license_class": "free", "source_url": "https://example.test/plugin",
						"source_revision": "cafebabe", "build_recipe": "scripts/build_plugin.py",
						"assets": []any{versionAsset},
					},
				},
				"assets": []any{desc},
			},
		},
	}
}

func mustRawCatalog(t *testing.T, raw map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal raw catalog: %v", err)
	}
	return data
}

func parsedRawCatalog(t *testing.T) map[string]any {
	t.Helper()
	return rawVersionAssetCatalogJSON()
}

func rawVersionAsset(t *testing.T, raw map[string]any) map[string]any {
	t.Helper()
	plugins := raw["plugins"].(map[string]any)
	plugin := plugins["custom"].(map[string]any)
	versions := plugin["versions"].(map[string]any)
	version := versions["1.0.0"].(map[string]any)
	assets := version["assets"].([]any)
	return assets[0].(map[string]any)
}

func rawDescriptor(t *testing.T, raw map[string]any) map[string]any {
	t.Helper()
	plugins := raw["plugins"].(map[string]any)
	plugin := plugins["custom"].(map[string]any)
	descs := plugin["assets"].([]any)
	return descs[0].(map[string]any)
}

func TestCatalogV2HostRequirementsDecodeAndValidation(t *testing.T) {
	// Valid catalog decodes optional version metadata and strict host
	// requirements for both version assets and descriptors.
	cat, err := parseCatalogV2(mustRawCatalog(t, parsedRawCatalog(t)), false)
	if err != nil {
		t.Fatalf("valid catalog rejected: %v", err)
	}
	cv := cat.Plugins["custom"].Versions["1.0.0"]
	if cv.License != "MIT" || cv.LicenseClass != "free" || cv.SourceRevision != "cafebabe" || cv.BuildRecipe != "scripts/build_plugin.py" {
		t.Fatalf("version metadata = %+v", cv)
	}
	if len(cv.Assets) != 1 || cv.Assets[0].HostRequirements == nil ||
		cv.Assets[0].HostRequirements.Libc == nil || cv.Assets[0].HostRequirements.Libc.MinVersion != "2.31" {
		t.Fatalf("version asset host requirements = %+v", cv.Assets)
	}
	if len(cat.Plugins["custom"].Assets) != 1 || cat.Plugins["custom"].Assets[0].Artifacts[0].HostRequirements.OS != "any" {
		t.Fatalf("descriptor = %+v", cat.Plugins["custom"].Assets)
	}

	// Optional version metadata may be absent (additive schema-2 cutover).
	noMeta := parsedRawCatalog(t)
	version := noMeta["plugins"].(map[string]any)["custom"].(map[string]any)["versions"].(map[string]any)["1.0.0"].(map[string]any)
	for _, k := range []string{"license", "license_url", "license_class", "source_url", "source_revision", "build_recipe"} {
		delete(version, k)
	}
	if _, err := parseCatalogV2(mustRawCatalog(t, noMeta), false); err != nil {
		t.Fatalf("catalog without optional metadata rejected: %v", err)
	}

	// Missing version asset host_requirements stays decodable for additive
	// catalog compatibility but selection fails closed before download.
	missingReq := parsedRawCatalog(t)
	delete(rawVersionAsset(t, missingReq), "host_requirements")
	parsed, err := parseCatalogV2(mustRawCatalog(t, missingReq), false)
	if err != nil {
		t.Fatalf("catalog missing version host_requirements rejected at decode: %v", err)
	}
	host := hostcompat.HostProfile{OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36", GLIBCXXMax: "3.4.30", Kernel: "6.6.12"}
	asset := parsed.Plugins["custom"].Versions["1.0.0"].Assets[0]
	chosen, sel, _, selErr := SelectAssetForHost(&CatalogVersion{PluginVersion: "1.0.0", Assets: []CatalogAsset{asset}}, host, "")
	if selErr == nil || chosen != nil {
		t.Fatalf("missing host_requirements selected %+v err=%v", chosen, selErr)
	}
	var se *hostcompat.SelectionError
	if !errors.As(selErr, &se) || sel == nil || len(sel.Rejected) == 0 ||
		!strings.Contains(strings.Join(sel.Rejected[0].Unmet, ","), "host_requirements is missing") {
		t.Fatalf("missing host_requirements rejection = %+v err=%v", sel, selErr)
	}

	cases := []struct {
		name    string
		mutate  func(t *testing.T, raw map[string]any)
		wantSub string
	}{
		{"version host req unknown key", func(t *testing.T, raw map[string]any) {
			req := rawVersionAsset(t, raw)["host_requirements"].(map[string]any)
			req["bogus"] = true
		}, "unknown field"},
		{"version host req missing glibcxx_max", func(t *testing.T, raw map[string]any) {
			req := rawVersionAsset(t, raw)["host_requirements"].(map[string]any)
			delete(req, "glibcxx_max")
		}, "glibcxx_max is required"},
		{"version host req missing bundled_libs", func(t *testing.T, raw map[string]any) {
			req := rawVersionAsset(t, raw)["host_requirements"].(map[string]any)
			delete(req, "bundled_libs")
		}, "bundled_libs is required"},
		{"version host req os mismatch", func(t *testing.T, raw map[string]any) {
			req := rawVersionAsset(t, raw)["host_requirements"].(map[string]any)
			req["arch"] = "arm64"
		}, "does not match asset linux/amd64"},
		{"version asset bad format", func(t *testing.T, raw map[string]any) {
			rawVersionAsset(t, raw)["format"] = "zip"
		}, "format"},
		{"version asset zero size", func(t *testing.T, raw map[string]any) {
			rawVersionAsset(t, raw)["size"] = 0
		}, "invalid size"},
		{"version asset bad sha", func(t *testing.T, raw map[string]any) {
			rawVersionAsset(t, raw)["sha256"] = "abc"
		}, "invalid sha256"},
		{"version asset bad url suffix", func(t *testing.T, raw map[string]any) {
			rawVersionAsset(t, raw)["url"] = "https://example.test/plugin.zip"
		}, "must end in .tar.gz"},
		{"version asset unsupported arch", func(t *testing.T, raw map[string]any) {
			rawVersionAsset(t, raw)["arch"] = "386"
		}, "arch"},
		{"version metadata invalid license_class", func(t *testing.T, raw map[string]any) {
			v := raw["plugins"].(map[string]any)["custom"].(map[string]any)["versions"].(map[string]any)["1.0.0"].(map[string]any)
			v["license_class"] = "copyleft"
		}, "license_class"},
		{"version metadata bad license_url", func(t *testing.T, raw map[string]any) {
			v := raw["plugins"].(map[string]any)["custom"].(map[string]any)["versions"].(map[string]any)["1.0.0"].(map[string]any)
			v["license_url"] = "javascript:alert(1)"
		}, "license_url"},
		{"version metadata untrimmed revision", func(t *testing.T, raw map[string]any) {
			v := raw["plugins"].(map[string]any)["custom"].(map[string]any)["versions"].(map[string]any)["1.0.0"].(map[string]any)
			v["source_revision"] = " cafebabe"
		}, "source_revision"},
		{"version metadata control recipe", func(t *testing.T, raw map[string]any) {
			v := raw["plugins"].(map[string]any)["custom"].(map[string]any)["versions"].(map[string]any)["1.0.0"].(map[string]any)
			v["build_recipe"] = "build\nrecipe"
		}, "build_recipe"},
		{"descriptor missing host_requirements", func(t *testing.T, raw map[string]any) {
			art := rawDescriptor(t, raw)["artifacts"].([]any)[0].(map[string]any)
			delete(art, "host_requirements")
		}, "host_requirements is required"},
		{"descriptor invalid host_requirements", func(t *testing.T, raw map[string]any) {
			art := rawDescriptor(t, raw)["artifacts"].([]any)[0].(map[string]any)
			art["host_requirements"] = map[string]any{"os": "windows", "arch": "any"}
		}, "host_requirements"},
		{"descriptor data artifact extra field", func(t *testing.T, raw map[string]any) {
			art := rawDescriptor(t, raw)["artifacts"].([]any)[0].(map[string]any)
			art["host_requirements"] = map[string]any{"os": "any", "arch": "any", "kernel_min": "5.10"}
		}, "only os and arch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := parsedRawCatalog(t)
			tc.mutate(t, raw)
			_, err := parseCatalogV2(mustRawCatalog(t, raw), false)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
}
