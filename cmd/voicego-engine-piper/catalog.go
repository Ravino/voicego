package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// catalog is the engine's cached, WIRE-code-keyed view of the piper voice
// catalogue. It is built ONCE in piperEngine.init by scanning the configured
// models_path and is read-only thereafter, so Languages / Voices / hasLanguage
// / hasVoice are lock-free cached reads.
//
// Wire-code mapping: each Piper VITS model ships with a <voice>.onnx.json
// sidecar carrying language.code / language.region (e.g. en_US / US). The scan
// normalises "_" → "-" so the wire code is "en-US" (matching the BCP-47-ish
// convention used elsewhere in the tree). When no sidecar exists, the wire
// code is the best-effort <lang>_<COUNTRY> prefix of the .onnx filename
// (en_US-amy-low → "en-US"; an unrecognisable prefix yields ""). Voice.name
// is the .onnx STEM — the catalog key the engine resolves to a bundle on a
// SynthRequest.
type catalog struct {
	languages      []*enginev1.Language
	voicesByLang   map[string][]*enginev1.Voice
	allVoices      []*enginev1.Voice
	bundlesByVoice map[string]*voiceBundle
}

// voiceBundle is the on-disk shape of one piper VITS model the scan resolved.
// It carries everything the real backend needs to open an OfflineTts handle:
// the absolute model + tokens paths and the espeak-ng-data dir sibling. The
// sample-rate hint comes from the .onnx.json (the live handle's sherpa-reported
// rate overrides this for the on-wire stamp; this is only the catalogue
// advertisement).
type voiceBundle struct {
	Name           string
	BundleDir      string
	ModelPath      string
	TokensPath     string
	DataDir        string
	Language       string
	Country        string
	SampleRateHint uint32
}

// piperModelCard is the subset of a Piper <voice>.onnx.json metadata file the
// scan consumes. Unknown keys are ignored by encoding/json.
type piperModelCard struct {
	Audio struct {
		SampleRate int    `json:"sample_rate"`
		Quality    string `json:"quality"`
	} `json:"audio"`
	Language struct {
		Code   string `json:"code"`
		Family string `json:"family"`
		Region string `json:"region"`
	} `json:"language"`
	Dataset string `json:"dataset"`
}

// scanModelsPath walks dir for piper VITS voice bundles and returns a slice of
// voiceBundle in deterministic (name-sorted) order. A bundle is a subdirectory
// containing exactly one *.onnx file plus a sibling tokens.txt plus an
// espeak-ng-data/ directory. Missing tokens.txt or missing espeak-ng-data
// disqualifies a candidate bundle (with a non-fatal logged skip — the next
// subdir is tried).
//
// The dir itself is also scanned as a top-level candidate so a single-bundle
// models_path (a directory that IS the bundle) works without an extra nesting
// level — though the convention is one subdir per voice and the example config
// + research host layout follow that convention.
//
// Returns (bundles, nil) on success; (nil, err) when dir does not exist or
// cannot be read. An existing dir with zero usable bundles yields (empty, nil)
// — the engine.init then turns that into ErrPiperInit with an actionable
// detail message.
func scanModelsPath(dir string) ([]voiceBundle, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: stat models_path %q: %w", ErrPiperInit, dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: models_path %q is not a directory", ErrPiperInit, dir)
	}

	candidates := []string{dir}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: read models_path %q: %w", ErrPiperInit, dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			candidates = append(candidates, filepath.Join(dir, e.Name()))
		}
	}

	var bundles []voiceBundle
	seen := make(map[string]struct{})
	for _, c := range candidates {
		b, ok := buildBundle(c)
		if !ok {
			continue
		}
		if _, dup := seen[b.Name]; dup {
			continue
		}
		seen[b.Name] = struct{}{}
		bundles = append(bundles, b)
	}
	sort.Slice(bundles, func(i, j int) bool { return bundles[i].Name < bundles[j].Name })
	return bundles, nil
}

// buildBundle inspects bundleDir for the Piper VITS bundle layout and returns
// (bundle, true) on a usable match, (zero, false) otherwise. A "usable" bundle
// has exactly one *.onnx file plus tokens.txt plus espeak-ng-data/. Multiple
// .onnx files in the same dir disqualify it (ambiguous; the operator should
// split the voices into subdirs).
func buildBundle(bundleDir string) (voiceBundle, bool) {
	des, err := os.ReadDir(bundleDir)
	if err != nil {
		return voiceBundle{}, false
	}
	var (
		onnx     string
		hasToks  bool
		hasDataD bool
	)
	for _, de := range des {
		nm := de.Name()
		switch {
		case !de.IsDir() && strings.HasSuffix(nm, ".onnx") && !strings.HasSuffix(nm, ".onnx.json"):
			if onnx != "" {
				return voiceBundle{}, false // ambiguous
			}
			onnx = nm
		case !de.IsDir() && nm == "tokens.txt":
			hasToks = true
		case de.IsDir() && nm == "espeak-ng-data":
			hasDataD = true
		}
	}
	if onnx == "" || !hasToks || !hasDataD {
		return voiceBundle{}, false
	}
	name := strings.TrimSuffix(onnx, ".onnx")
	b := voiceBundle{
		Name:       name,
		BundleDir:  bundleDir,
		ModelPath:  filepath.Join(bundleDir, onnx),
		TokensPath: filepath.Join(bundleDir, "tokens.txt"),
		DataDir:    filepath.Join(bundleDir, "espeak-ng-data"),
	}
	if card, ok := readModelCard(b.ModelPath + ".json"); ok {
		b.Language, b.Country = wireLanguage(card)
		if card.Audio.SampleRate > 0 {
			b.SampleRateHint = uint32(card.Audio.SampleRate)
		}
	}
	if b.Language == "" {
		b.Language = langFromVoiceName(name)
	}
	return b, true
}

// readModelCard decodes a Piper <voice>.onnx.json sidecar. A missing /
// malformed file is NOT fatal: the bundle is still usable, just without the
// metadata-driven language + rate hints.
func readModelCard(path string) (piperModelCard, bool) {
	data, err := os.ReadFile(path) //nolint:gosec // operator-supplied models_path
	if err != nil {
		return piperModelCard{}, false
	}
	var card piperModelCard
	if err := json.Unmarshal(data, &card); err != nil {
		return piperModelCard{}, false
	}
	return card, true
}

// wireLanguage normalises the Piper language card onto the canonical SSIP wire
// convention (apitypes.NormalizeLanguageTag: "_" → "-", region upper-case). Returns
// (wireCode, country). When card.Language.Code is empty, falls back to family.
func wireLanguage(card piperModelCard) (string, string) {
	code := card.Language.Code
	if code == "" {
		code = card.Language.Family
	}
	return apitypes.NormalizeLanguageTag(code), card.Language.Region
}

// langFromVoiceName extracts a best-effort wire language from a Piper voice id
// "<lang>_<COUNTRY>-<dataset>-<quality>" when no .onnx.json is present.
// "en_US-amy-low" → "en-US". Returns "" when the prefix doesn't look like a
// language tag (avoids mislabelling arbitrary names).
func langFromVoiceName(name string) string {
	idx := strings.IndexByte(name, '-')
	if idx <= 0 {
		return ""
	}
	prefix := name[:idx]
	// Heuristic: a lang_COUNTRY prefix contains an underscore (e.g. "en_US") OR
	// is a short ISO code (≤3 letters, e.g. "ru", "fr"). Anything else is too
	// ambiguous to trust.
	if !strings.ContainsAny(prefix, "_") && len(prefix) > 3 {
		return ""
	}
	return apitypes.NormalizeLanguageTag(prefix)
}

// newCatalog builds a catalog from the scanned bundles. Built once; never
// mutated after return. defaultRate is the engine-advertised default rate
// used for catalogue entries whose .onnx.json lacked a sample_rate hint.
func newCatalog(bundles []voiceBundle, defaultRate uint32) *catalog {
	c := &catalog{
		voicesByLang:   make(map[string][]*enginev1.Voice, len(bundles)),
		allVoices:      make([]*enginev1.Voice, 0, len(bundles)),
		bundlesByVoice: make(map[string]*voiceBundle, len(bundles)),
	}
	seenLang := make(map[string]struct{}, len(bundles))
	for i := range bundles {
		bundle := bundles[i] // copy
		rate := bundle.SampleRateHint
		if rate == 0 {
			rate = defaultRate
		}
		lang := apitypes.NormalizeLanguageTag(bundle.Language)
		bundle.Language = lang
		v := &enginev1.Voice{
			Name:       bundle.Name,
			Language:   lang,
			Variant:    bundle.Country,
			SampleRate: rate,
		}
		c.allVoices = append(c.allVoices, v)
		c.bundlesByVoice[bundle.Name] = &bundle
		if lang == "" {
			continue
		}
		c.voicesByLang[lang] = append(c.voicesByLang[lang], v)
		if _, dup := seenLang[lang]; !dup {
			seenLang[lang] = struct{}{}
			c.languages = append(c.languages, &enginev1.Language{Code: lang, Name: bundle.Country})
		}
	}
	sort.Slice(c.languages, func(i, j int) bool {
		return c.languages[i].GetCode() < c.languages[j].GetCode()
	})
	return c
}

func (c *catalog) listLanguages() []*enginev1.Language {
	if c == nil {
		return nil
	}
	return c.languages
}

// listVoices returns the voices for the given wire code; "" = all voices.
// Exact canonical bucket wins; otherwise every apitypes.MatchLanguage bucket is
// concatenated in deterministic language order.
func (c *catalog) listVoices(language string) []*enginev1.Voice {
	if c == nil {
		return nil
	}
	if language == "" {
		return c.allVoices
	}
	norm := apitypes.NormalizeLanguageTag(language)
	if norm == "" {
		return nil
	}
	if vs := c.voicesByLang[norm]; len(vs) > 0 {
		return vs
	}
	var out []*enginev1.Voice
	for _, l := range c.languages {
		key := l.GetCode()
		if key == norm || !apitypes.MatchLanguage(key, norm) {
			continue
		}
		out = append(out, c.voicesByLang[key]...)
	}
	return out
}

func (c *catalog) hasLanguage(language string) bool {
	if c == nil {
		return false
	}
	norm := apitypes.NormalizeLanguageTag(language)
	if norm == "" {
		return false
	}
	if _, ok := c.voicesByLang[norm]; ok {
		return true
	}
	for key := range c.voicesByLang {
		if apitypes.MatchLanguage(key, norm) {
			return true
		}
	}
	return false
}

// hasVoice reports whether the engine has the named voice bundle.
func (c *catalog) hasVoice(voice string) bool {
	if c == nil {
		return false
	}
	_, ok := c.bundlesByVoice[voice]
	return ok
}

// bundleFor returns the voiceBundle for name, or nil if absent.
func (c *catalog) bundleFor(name string) *voiceBundle {
	if c == nil {
		return nil
	}
	return c.bundlesByVoice[name]
}

// resolveModelsPath picks the configured models_path, falling back to the first
// existing entry of modelsPathCandidates. Returns "" if none exists — the
// engine.init then fails ErrPiperInit with the candidate list in the detail
// message.
func resolveModelsPath(configured string) string {
	if configured != "" {
		return configured
	}
	for _, c := range modelsPathCandidates {
		info, err := os.Stat(c)
		if err == nil && info.IsDir() {
			return c
		}
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
	}
	return ""
}
