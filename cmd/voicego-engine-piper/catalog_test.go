package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// fakeBundle materialises a usable VITS bundle layout under dir: a single
// <voice>.onnx (empty file), the sibling tokens.txt, an espeak-ng-data
// subdirectory, and an optional <voice>.onnx.json sidecar carrying the
// language metadata.
func fakeBundle(t *testing.T, root, voice, sidecarJSON string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "espeak-ng-data"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{voice + ".onnx", "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if sidecarJSON != "" {
		if err := os.WriteFile(filepath.Join(root, voice+".onnx.json"), []byte(sidecarJSON), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestScanModelsPath_OneBundle confirms the scan finds a single subdir bundle
// + reads its sidecar metadata.
func TestScanModelsPath_OneBundle(t *testing.T) {
	dir := t.TempDir()
	bundleDir := filepath.Join(dir, "vits-piper-en_US-amy-low")
	fakeBundle(t, bundleDir, "en_US-amy-low", `{
		"audio": {"sample_rate": 16000},
		"language": {"code": "en_US", "family": "en", "region": "US"}
	}`)

	bundles, err := scanModelsPath(dir)
	if err != nil {
		t.Fatalf("scanModelsPath: %v", err)
	}
	if len(bundles) != 1 {
		t.Fatalf("bundles = %d, want 1", len(bundles))
	}
	b := bundles[0]
	if b.Name != "en_US-amy-low" {
		t.Errorf("name = %q, want en_US-amy-low", b.Name)
	}
	if b.Language != "en-US" {
		t.Errorf("language = %q, want en-US (normalised from en_US)", b.Language)
	}
	if b.Country != "US" {
		t.Errorf("country = %q, want US", b.Country)
	}
	if b.SampleRateHint != 16000 {
		t.Errorf("sample rate hint = %d, want 16000", b.SampleRateHint)
	}
	if b.ModelPath != filepath.Join(bundleDir, "en_US-amy-low.onnx") {
		t.Errorf("model path = %q", b.ModelPath)
	}
	if b.TokensPath != filepath.Join(bundleDir, "tokens.txt") {
		t.Errorf("tokens path = %q", b.TokensPath)
	}
	if b.DataDir != filepath.Join(bundleDir, "espeak-ng-data") {
		t.Errorf("data dir = %q", b.DataDir)
	}
}

// TestScanModelsPath_NoSidecarFallback exercises the langFromVoiceName fallback
// when the sidecar JSON is absent.
func TestScanModelsPath_NoSidecarFallback(t *testing.T) {
	dir := t.TempDir()
	bundleDir := filepath.Join(dir, "vits-piper-de_DE-thorsten-low")
	fakeBundle(t, bundleDir, "de_DE-thorsten-low", "")

	bundles, err := scanModelsPath(dir)
	if err != nil {
		t.Fatalf("scanModelsPath: %v", err)
	}
	if len(bundles) != 1 {
		t.Fatalf("bundles = %d, want 1", len(bundles))
	}
	if bundles[0].Language != "de-DE" {
		t.Errorf("language = %q, want de-DE (filename fallback)", bundles[0].Language)
	}
}

// TestScanModelsPath_MultipleBundlesSorted confirms multi-bundle scans return
// in deterministic name-sorted order.
func TestScanModelsPath_MultipleBundlesSorted(t *testing.T) {
	dir := t.TempDir()
	for _, voice := range []string{"en_US-amy-low", "en_US-amy-medium", "de_DE-thorsten-low"} {
		fakeBundle(t, filepath.Join(dir, voice), voice, "")
	}

	bundles, err := scanModelsPath(dir)
	if err != nil {
		t.Fatalf("scanModelsPath: %v", err)
	}
	if len(bundles) != 3 {
		t.Fatalf("bundles = %d, want 3", len(bundles))
	}
	want := []string{"de_DE-thorsten-low", "en_US-amy-low", "en_US-amy-medium"}
	for i, b := range bundles {
		if b.Name != want[i] {
			t.Errorf("bundle[%d] = %q, want %q", i, b.Name, want[i])
		}
	}
}

// TestScanModelsPath_IncompleteBundleSkipped — a subdir missing tokens.txt or
// espeak-ng-data is silently skipped (the next subdir is tried) rather than
// failing the scan.
func TestScanModelsPath_IncompleteBundleSkipped(t *testing.T) {
	dir := t.TempDir()
	// Good bundle.
	fakeBundle(t, filepath.Join(dir, "en_US-amy-low"), "en_US-amy-low", "")
	// Bad bundle: missing espeak-ng-data.
	badDir := filepath.Join(dir, "broken-voice")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"broken.onnx", "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(badDir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	bundles, err := scanModelsPath(dir)
	if err != nil {
		t.Fatalf("scanModelsPath: %v", err)
	}
	if len(bundles) != 1 {
		t.Fatalf("bundles = %d, want 1 (broken-voice should have been skipped)", len(bundles))
	}
	if bundles[0].Name != "en_US-amy-low" {
		t.Errorf("kept bundle = %q, want en_US-amy-low", bundles[0].Name)
	}
}

// TestScanModelsPath_AmbiguousOnnxSkipped — a subdir with two .onnx files is
// ambiguous and skipped (the operator must split into per-voice subdirs).
func TestScanModelsPath_AmbiguousOnnxSkipped(t *testing.T) {
	dir := t.TempDir()
	ambig := filepath.Join(dir, "ambiguous")
	if err := os.MkdirAll(filepath.Join(ambig, "espeak-ng-data"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"a.onnx", "b.onnx", "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(ambig, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	bundles, err := scanModelsPath(dir)
	if err != nil {
		t.Fatalf("scanModelsPath: %v", err)
	}
	if len(bundles) != 0 {
		t.Errorf("expected 0 bundles (ambiguous subdir should have been skipped), got %d", len(bundles))
	}
}

// TestScanModelsPath_NonexistentPath returns an actionable wrapped error.
func TestScanModelsPath_NonexistentPath(t *testing.T) {
	_, err := scanModelsPath("/nonexistent/path/does/not/exist")
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, ErrPiperInit) {
		t.Errorf("err = %v, want wraps ErrPiperInit", err)
	}
}

func TestCatalogLookup(t *testing.T) {
	bundles := []voiceBundle{
		{Name: "en_US-amy-low", Language: "en-US", Country: "US", SampleRateHint: 16000},
		{Name: "en_US-amy-medium", Language: "en-US", Country: "US", SampleRateHint: 22050},
		{Name: "de_DE-thorsten-low", Language: "de-DE", Country: "DE", SampleRateHint: 16000},
	}
	c := newCatalog(bundles, 16000)

	if len(c.listVoices("")) != 3 {
		t.Errorf("all voices = %d, want 3", len(c.listVoices("")))
	}
	if vs := c.listVoices("en-US"); len(vs) != 2 {
		t.Errorf("en-US voices = %d, want 2", len(vs))
	}
	if !c.hasLanguage("en-US") {
		t.Error("expected en-US in languages")
	}
	if !c.hasLanguage("de-DE") {
		t.Error("expected de-DE in languages")
	}
	if c.hasLanguage("fr") {
		t.Error("did not expect fr in languages")
	}
	if !c.hasVoice("en_US-amy-low") {
		t.Error("expected en_US-amy-low in catalogue")
	}
	if c.hasVoice("nonesuch") {
		t.Error("did not expect nonesuch in catalogue")
	}
	if b := c.bundleFor("en_US-amy-medium"); b == nil {
		t.Error("bundleFor en_US-amy-medium returned nil")
	} else if b.SampleRateHint != 22050 {
		t.Errorf("medium bundle rate hint = %d, want 22050", b.SampleRateHint)
	}

	// Languages must be sorted by wire code.
	langs := c.listLanguages()
	for i := 1; i < len(langs); i++ {
		if langs[i-1].GetCode() > langs[i].GetCode() {
			t.Errorf("languages not sorted: %q > %q", langs[i-1].GetCode(), langs[i].GetCode())
		}
	}
}

// TestCatalogPerVoiceSampleRate ensures the catalogue advertises the
// per-bundle sample rate hint (the Variant C heterogeneous-rate hinge — two
// voices in the same plugin can report different rates).
func TestCatalogPerVoiceSampleRate(t *testing.T) {
	bundles := []voiceBundle{
		{Name: "low", Language: "en-US", SampleRateHint: 16000},
		{Name: "medium", Language: "en-US", SampleRateHint: 22050},
	}
	c := newCatalog(bundles, 16000)
	for _, v := range c.listVoices("") {
		switch v.GetName() {
		case "low":
			if v.GetSampleRate() != 16000 {
				t.Errorf("low rate = %d, want 16000", v.GetSampleRate())
			}
		case "medium":
			if v.GetSampleRate() != 22050 {
				t.Errorf("medium rate = %d, want 22050", v.GetSampleRate())
			}
		}
	}
}

// TestCatalogFallbackToDefaultRate confirms a bundle without a sidecar rate
// hint uses the catalogue default.
func TestCatalogFallbackToDefaultRate(t *testing.T) {
	bundles := []voiceBundle{
		{Name: "novoice", Language: "en", SampleRateHint: 0},
	}
	c := newCatalog(bundles, 16000)
	if c.listVoices("")[0].GetSampleRate() != 16000 {
		t.Errorf("rate = %d, want default 16000", c.listVoices("")[0].GetSampleRate())
	}
}

func TestLangFromVoiceName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"en_US-amy-low", "en-US"},
		{"de_DE-thorsten-low", "de-DE"},
		{"ru-voice-low", "ru"},
		{"fr-voice", "fr"},
		{"unrecognised-voicename-x", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := langFromVoiceName(tc.in); got != tc.want {
			t.Errorf("langFromVoiceName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveModelsPath_ConfiguredWins(t *testing.T) {
	dir := t.TempDir()
	got := resolveModelsPath(dir)
	if got != dir {
		t.Errorf("resolveModelsPath(%q) = %q, want configured value", dir, got)
	}
}

// TestCatalog_CanonicalTagLookup pins that piper's catalog keys are canonical
// BCP-47 and that canonical/lower-case/region-less wire queries resolve.
func TestCatalog_CanonicalTagLookup(t *testing.T) {
	bundles := []voiceBundle{
		{Name: "en_US-amy-low", Language: "en_us", Country: "US", SampleRateHint: 16000},
		{Name: "es_MX-claude", Language: "es-mx", Country: "MX", SampleRateHint: 22050},
		{Name: "es_419-latam", Language: "es_419", Country: "419", SampleRateHint: 22050},
	}
	c := newCatalog(bundles, 16000)
	if !c.hasLanguage("en-US") || !c.hasLanguage("en-us") {
		t.Error("catalog does not accept canonical/lower-case en-US")
	}
	if !c.hasLanguage("es-419") {
		t.Error("catalog does not accept es-419")
	}
	if c.hasLanguage("es-ES") {
		t.Error("es-419/es-MX catalog must not match es-ES")
	}
	if vs := c.listVoices("en-US"); len(vs) != 1 || vs[0].GetName() != "en_US-amy-low" {
		t.Errorf("listVoices(en-US) = %v", vs)
	}
	if vs := c.listVoices("es-MX"); len(vs) != 1 || vs[0].GetName() != "es_MX-claude" {
		t.Errorf("listVoices(es-MX) = %v", vs)
	}
	if vs := c.listVoices("es-419"); len(vs) != 1 || vs[0].GetName() != "es_419-latam" {
		t.Errorf("listVoices(es-419) = %v", vs)
	}
	if vs := c.listVoices("es"); len(vs) != 2 {
		t.Errorf("listVoices(es) = %d voices, want 2", len(vs))
	}
}
