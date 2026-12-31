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
	defaultSampleRate = uint32(22050)
)

// catalog is the engine's cached, immutable view of installed voice packs,
// built once at init and read-only afterwards (no locks on the control path).
type catalog struct {
	entries   []catalogEntry
	byID      map[string]catalogEntry // lowercase wire id/alias -> entry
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
// preset ids; unknown pack ids fall back to the entry marked default or the
// alphabetically-first entry.
var preferredDefaultVoices = []string{"diktor"}

// buildCatalog sanitises backend-discovered entries into the wire catalogue.
func buildCatalog(entries []catalogEntry, listErr error, voicesDir string, cfg config, logger *slog.Logger) (*catalog, error) {
	if logger == nil {
		logger = slog.Default()
	}
	cat := &catalog{
		byID: make(map[string]catalogEntry),
		languages: []*enginev1.Language{
			{Code: languageCode, Name: "Russian"},
		},
	}
	if listErr != nil {
		cat.issue = fmt.Sprintf("cannot read Tremola voice pack from %s: %v; install the full voice pack (pack.json, meta.tsv, voice.pcm, engine.json, dicts/)", voicesDir, listErr)
		return cat, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	hadDefault := false
	for _, entry := range entries {
		id := strings.TrimSpace(entry.ID)
		if id == "" || strings.ContainsRune(id, 0) || hasSpaceOrControl(id) {
			logger.Warn("tremola: skipping voice with invalid id", "id", entry.ID)
			continue
		}
		key := strings.ToLower(id)
		if _, dup := cat.byID[key]; dup {
			logger.Warn("tremola: skipping duplicate voice id", "id", id)
			continue
		}
		lang := apitypes.NormalizeLanguageTag(strings.TrimSpace(entry.Language))
		if lang != "" && !apitypes.MatchLanguage(lang, languageCode) {
			logger.Warn("tremola: skipping unsupported-language voice", "id", id, "language", entry.Language)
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
			logger.Warn("tremola: skipping voice without a pack path", "id", id)
			continue
		}
		cat.entries = append(cat.entries, entry)
		cat.byID[key] = entry
		if entry.Default {
			hadDefault = true
		}
		cat.voices = append(cat.voices, &enginev1.Voice{
			Name:       id,
			Language:   languageCode,
			Gender:     genderForVoice(id),
			SampleRate: entry.SampleRate,
		})
	}
	// Canonical ids take priority over aliases; register aliases afterwards.
	for _, entry := range cat.entries {
		for _, alias := range entry.Aliases {
			alias = strings.ToLower(strings.TrimSpace(alias))
			if alias == "" {
				continue
			}
			if _, exists := cat.byID[alias]; !exists {
				cat.byID[alias] = entry
			}
		}
	}
	if len(cat.entries) == 0 {
		if cat.issue == "" {
			cat.issue = fmt.Sprintf("no Tremola voice pack found in %s; install the full pack directory (for example %s/full with pack.json, meta.tsv, voice.pcm and dicts/)", voicesDir, voicesDir)
		}
		return cat, nil
	}
	if err := cat.chooseDefault(cfg, hadDefault, logger); err != nil {
		return nil, err
	}
	return cat, nil
}

func genderForVoice(id string) string {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "diktor", "petrovich", "faraon", "kingkong", "titan", "pyero", "kapitan":
		return "male"
	case "gremlin", "mysh", "elfy":
		return "female"
	default:
		return ""
	}
}

func (c *catalog) chooseDefault(cfg config, hadDefault bool, logger *slog.Logger) error {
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
	if hadDefault {
		for _, entry := range c.entries {
			if entry.Default {
				c.defaultVoice = entry.ID
				return nil
			}
		}
	}
	c.defaultVoice = c.entries[0].ID
	if logger != nil {
		logger.Info("tremola: default voice selected from installed pack", "voice", c.defaultVoice)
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
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return catalogEntry{}, false
	}
	entry, ok := c.byID[name]
	return entry, ok
}

// listVoices returns the cached voice list filtered by an optional BCP-47
// language.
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
		out = append(out, &enginev1.Voice{
			Name:       v.Name,
			Language:   v.Language,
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
