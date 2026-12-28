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

// catalog is the engine's cached, immutable view of installed voice packs,
// built once at init and read-only afterwards (no locks on the control path).
type catalog struct {
	entries   []catalogEntry
	byID      map[string]catalogEntry // lowercase wire id -> entry
	languages []*enginev1.Language
	voices    []*enginev1.Voice
	// defaultVoice is the advertised EngineInfo.default_voice; empty when
	// the catalog is empty.
	defaultVoice string
	// issue is a non-empty actionable message when no usable voice packs were
	// found (missing directory, unreadable, or zero Russian packs).
	issue string
}

// preferredDefaultVoices is the default-voice preference order among the known
// pack names; unknown pack ids fall back to the alphabetically-first entry.
var preferredDefaultVoices = []string{"lina", "dan"}

// buildCatalog sanitises backend-discovered entries into the wire catalogue.
// Non-Russian or malformed entries are skipped with a warning. When the
// catalogue ends up empty, issue explains how to install voice packs and
// Validate reports it as an actionable failure.
func buildCatalog(entries []catalogEntry, listErr error, voicesDir string, cfg config, logger *slog.Logger) (*catalog, error) {
	if logger == nil {
		logger = slog.Default()
	}
	cat := &catalog{
		byID:      make(map[string]catalogEntry),
		languages: []*enginev1.Language{{Code: languageCode, Name: "Russian"}},
	}
	if listErr != nil {
		cat.issue = fmt.Sprintf("cannot read voice packs from %s: %v; install .lgp voice packs (for example %s/lina/lina.lgp and %s/dan/dan.lgp)", voicesDir, listErr, voicesDir, voicesDir)
		return cat, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	for _, entry := range entries {
		id := strings.ToLower(strings.TrimSpace(entry.ID))
		if id == "" || strings.ContainsRune(id, 0) || hasSpaceOrControl(id) {
			logger.Warn("largo: skipping voice pack with invalid id", "id", entry.ID)
			continue
		}
		if _, dup := cat.byID[id]; dup {
			logger.Warn("largo: skipping duplicate voice pack id", "id", id)
			continue
		}
		lang := apitypes.NormalizeLanguageTag(strings.TrimSpace(entry.Language))
		if lang != "" && !apitypes.MatchLanguage(lang, languageCode) {
			logger.Warn("largo: skipping non-Russian voice pack", "id", id, "language", entry.Language)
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
		cat.entries = append(cat.entries, entry)
		cat.byID[id] = entry
		cat.voices = append(cat.voices, &enginev1.Voice{
			Name:       id,
			Language:   languageCode,
			Gender:     genderForVoice(id, entry.Name),
			SampleRate: entry.SampleRate,
		})
	}
	if len(cat.entries) == 0 {
		if cat.issue == "" {
			cat.issue = fmt.Sprintf("no voice packs found in %s; install .lgp voice packs (for example %s/lina/lina.lgp and %s/dan/dan.lgp)", voicesDir, voicesDir, voicesDir)
		}
		return cat, nil
	}
	if err := cat.chooseDefault(cfg, logger); err != nil {
		return nil, err
	}
	for key := range cfg.VoiceTones {
		if _, ok := cat.find(key); !ok {
			return nil, fmt.Errorf("voice_tones references unknown voice %q (available: %s)", key, cat.availableIDs())
		}
	}
	for key := range cfg.VoicePresets {
		if _, ok := cat.find(key); !ok {
			return nil, fmt.Errorf("voice_presets references unknown voice %q (available: %s)", key, cat.availableIDs())
		}
	}
	return cat, nil
}

func genderForVoice(id, name string) string {
	for _, candidate := range []string{id, name} {
		key := strings.ToLower(strings.TrimSpace(candidate))
		if i := strings.IndexAny(key, "_-"); i > 0 {
			key = key[:i]
		}
		switch key {
		case "lina":
			return "female"
		case "dan":
			return "male"
		}
	}
	return ""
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
		logger.Info("largo: default voice selected from installed packs", "voice", c.defaultVoice)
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

// find resolves a wire voice name (pack id or display name, case-insensitive).
func (c *catalog) find(name string) (catalogEntry, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return catalogEntry{}, false
	}
	if entry, ok := c.byID[name]; ok {
		return entry, true
	}
	for _, entry := range c.entries {
		if strings.ToLower(strings.TrimSpace(entry.Name)) == name {
			return entry, true
		}
	}
	return catalogEntry{}, false
}

// listVoices returns the cached voice list filtered by an optional BCP-47
// language. The returned slice and entries are immutable.
func (c *catalog) listVoices(language string) []*enginev1.Voice {
	if language == "" {
		return c.voices
	}
	out := make([]*enginev1.Voice, 0, len(c.voices))
	for _, v := range c.voices {
		if apitypes.MatchLanguage(v.Language, language) {
			out = append(out, v)
		}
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
