package main

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"unicode"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

const (
	languageCode      = "ru"
	ukrainianCode     = "uk"
	defaultSampleRate = uint32(22050)
)

// catalog is the engine's cached, immutable view of installed voice packs,
// built once at init and read-only afterwards (no locks on the control path).
type catalog struct {
	entries   []catalogEntry
	byID      map[string]catalogEntry // lowercase wire id -> entry
	languages []*enginev1.Language
	voices    []*enginev1.Voice
	// defaultVoice is advertised EngineInfo.default_voice; empty when the
	// catalog is empty.
	defaultVoice string
	// issue is a non-empty actionable message when no usable voice packs were
	// found (missing directory, unreadable, or zero packs).
	issue string
}

// preferredDefaultVoices is the default-voice preference order among the known
// pack names; unknown pack ids fall back to the alphabetically-first entry.
var preferredDefaultVoices = []string{"egor"}

// buildCatalog sanitises backend-discovered entries into the wire catalogue.
func buildCatalog(entries []catalogEntry, listErr error, voicesDir string, cfg config, logger *slog.Logger) (*catalog, error) {
	if logger == nil {
		logger = slog.Default()
	}
	cat := &catalog{
		byID: make(map[string]catalogEntry),
		languages: []*enginev1.Language{
			{Code: languageCode, Name: "Russian"},
			{Code: ukrainianCode, Name: "Ukrainian"},
		},
	}
	if listErr != nil {
		cat.issue = fmt.Sprintf("cannot read voice packs from %s: %v; install a pack directory containing meta.tsv, pack.json and units.pcm", voicesDir, listErr)
		return cat, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	for _, entry := range entries {
		id := strings.TrimSpace(entry.ID)
		if id == "" || strings.ContainsRune(id, 0) || hasSpaceOrControl(id) {
			logger.Warn("kadet: skipping voice pack with invalid id", "id", entry.ID)
			continue
		}
		if _, dup := cat.byID[strings.ToLower(id)]; dup {
			logger.Warn("kadet: skipping duplicate voice pack id", "id", id)
			continue
		}
		lang := apitypes.NormalizeLanguageTag(strings.TrimSpace(entry.Language))
		if lang != "" && !apitypes.MatchLanguage(lang, languageCode) && !apitypes.MatchLanguage(lang, ukrainianCode) {
			logger.Warn("kadet: skipping unsupported-language voice pack", "id", id, "language", entry.Language)
			continue
		}
		entry.ID = id
		entry.Language = languageCode
		if strings.TrimSpace(entry.Name) == "" {
			entry.Name = id
		}
		if entry.SampleRate == 0 {
			entry.SampleRate = defaultSampleRate
		}
		if strings.TrimSpace(entry.Path) == "" {
			logger.Warn("kadet: skipping voice pack without a path", "id", id)
			continue
		}
		cat.entries = append(cat.entries, entry)
		cat.byID[strings.ToLower(id)] = entry
		cat.voices = append(cat.voices, &enginev1.Voice{
			Name:       id,
			Language:   languageCode,
			Gender:     genderForVoice(id),
			SampleRate: entry.SampleRate,
		})
	}
	if len(cat.entries) == 0 {
		if cat.issue == "" {
			cat.issue = fmt.Sprintf("no voice packs found in %s; install a pack directory containing meta.tsv, pack.json and units.pcm (for example %s/egor)", voicesDir, voicesDir)
		}
		return cat, nil
	}
	if err := cat.chooseDefault(cfg, logger); err != nil {
		return nil, err
	}
	return cat, nil
}

func genderForVoice(id string) string {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "egor":
		return "male"
	default:
		return ""
	}
}

func (c *catalog) chooseDefault(cfg config, logger *slog.Logger) error {
	if configured := strings.TrimSpace(cfg.DefaultVoice); configured != "" {
		entry, ok := c.find(configured)
		if !ok {
			return fmt.Errorf("default_voice %q is not installed (available: %s)", configured, c.availableIDs())
		}
		c.defaultVoice = entry.ID
		return nil
	}
	for _, candidate := range preferredDefaultVoices {
		if entry, ok := c.find(candidate); ok {
			c.defaultVoice = entry.ID
			return nil
		}
	}
	c.defaultVoice = c.entries[0].ID
	if logger != nil {
		logger.Info("kadet: default voice selected from installed packs", "voice", c.defaultVoice)
	}
	return nil
}

func (c *catalog) availableIDs() string {
	ids := make([]string, 0, len(c.entries))
	for _, entry := range c.entries {
		ids = append(ids, entry.ID)
	}
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}

func (c *catalog) find(name string) (catalogEntry, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return catalogEntry{}, false
	}
	entry, ok := c.byID[strings.ToLower(name)]
	return entry, ok
}

// listVoices returns the cached voice list filtered by an optional BCP-47
// language. The pack supports both ru and uk; for a uk request the returned
// entry advertises the uk language tag.
func (c *catalog) listVoices(language string) []*enginev1.Voice {
	if language == "" {
		return c.voices
	}
	match := false
	for _, l := range c.languages {
		if apitypes.MatchLanguage(l.Code, language) {
			match = true
			break
		}
	}
	if !match {
		return nil
	}
	out := make([]*enginev1.Voice, 0, len(c.voices))
	for _, v := range c.voices {
		voiceLang := v.Language
		if apitypes.MatchLanguage(language, ukrainianCode) {
			voiceLang = ukrainianCode
		}
		out = append(out, &enginev1.Voice{
			Name:       v.Name,
			Language:   voiceLang,
			Variant:    v.Variant,
			Gender:     v.Gender,
			SampleRate: v.SampleRate,
		})
	}
	return out
}

func hasSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
