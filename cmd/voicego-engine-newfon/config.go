package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	enginesdk "voicego/pkg/sdk/engine"
)

type config struct {
	DefaultVoice        string            `toml:"default_voice"`
	SampleRate          int               `toml:"sample_rate"`
	Rate                int               `toml:"rate"`
	Pitch               int               `toml:"pitch"`
	Inflection          int               `toml:"inflection"`
	Acceleration        int               `toml:"acceleration"`
	InterclausePause    int               `toml:"interclause_pause"`
	ZeroCountMin        int               `toml:"zero_count_min"`
	LegacyRateAlgorithm bool              `toml:"legacy_rate_algorithm"`
	DecimalPoint        bool              `toml:"decimal_point"`
	DecimalComma        bool              `toml:"decimal_comma"`
	UseRulex            bool              `toml:"use_rulex"`
	RulexDictionary     string            `toml:"rulex_dictionary"`
	DataPath            string            `toml:"data_path"`
	Characters          map[string]string `toml:"characters"`
	SingleCharacters    map[string]string `toml:"single_characters"`
	Dictionary          map[string]string `toml:"dictionary"`
}

func defaultConfig() config {
	return config{
		DefaultVoice: voices[0].name, SampleRate: 10000,
		Rate: 30, Pitch: 50, Inflection: 50, InterclausePause: 100, ZeroCountMin: 3,
		LegacyRateAlgorithm: true, DecimalPoint: true, DecimalComma: true,
		Characters: map[string]string{
			"e": "е", "j": "дж", "x": "кс", "y": "ы", "ґ": "г", "і": "и",
			"ѣ": "е", "ѳ": "ф", "ѵ": "и", "ў": "у",
		},
		SingleCharacters: map[string]string{
			"б": "бэ", "в": "вэ", "г": "гэ", "д": "дэ", "ж": "же", "з": "зэ", "й": "и краткое",
			"к": "ка", "л": "эль", "м": "эм", "н": "эн", "п": "пэ", "р": "эр", "с": "эс", "т": "тэ",
			"ф": "эф", "х": "ха", "ц": "це", "ч": "че", "ш": "ша", "щ": "ща", "ъ": "твёрдый знак", "ь": "мягкий знак",
			"і": "и десятеричное", "ѣ": "ять", "ѳ": "фита", "ѵ": "ижица", "ў": "у краткое", "ґ": "гэ взрывное",
			"a": "эй", "b": "би", "c": "си", "d": "ди", "e": "и", "f": "эф", "g": "джи", "h": "эйчь",
			"i": "ай", "j": "джей", "k": "кей", "l": "эл", "m": "эм", "n": "эн", "o": "оу", "p": "пи",
			"q": "къю", "r": "ар", "s": "эс", "t": "ти", "u": "ю", "v": "ви", "w": "даблъю", "x": "экс", "y": "вай", "z": "зэт",
		},
	}
}

func loadConfig() (config, error) {
	data, err := enginesdk.ConfigBytes()
	if errors.Is(err, enginesdk.ErrNoConfig) {
		return defaultConfig(), nil
	}
	if err != nil {
		return config{}, err
	}
	return parseConfig(string(data))
}

func parseConfig(text string) (config, error) {
	cfg := defaultConfig()
	metadata, err := toml.Decode(text, &cfg)
	if err != nil {
		return config{}, err
	}
	for _, key := range metadata.Undecoded() {
		name := ""
		if len(key) > 0 {
			name = key[len(key)-1]
		}
		switch name {
		case "interpolation_multiplier", "interpolation_algorithm":
			return config{}, fmt.Errorf("%s was removed; set sample_rate to the desired output rate", name)
		}
		return config{}, fmt.Errorf("unknown Newfon setting %s", key)
	}
	cfg.RulexDictionary = normalizeRulexDictionary(cfg.RulexDictionary)
	cfg.DataPath = strings.TrimSpace(cfg.DataPath)
	if cfg.RulexDictionary != "" && !filepath.IsAbs(cfg.RulexDictionary) {
		return config{}, fmt.Errorf("rulex_dictionary %q must be an absolute path", cfg.RulexDictionary)
	}
	if index := voiceIndex(cfg.DefaultVoice); cfg.DefaultVoice == "" || index < 0 {
		return config{}, fmt.Errorf("unknown default_voice %q", cfg.DefaultVoice)
	} else {
		cfg.DefaultVoice = voices[index].name
	}
	limits := []struct {
		name                string
		value, lower, upper int
	}{
		{"sample_rate", cfg.SampleRate, 8000, 96000}, {"rate", cfg.Rate, 0, 150},
		{"pitch", cfg.Pitch, 0, 100}, {"inflection", cfg.Inflection, 0, 100},
		{"acceleration", cfg.Acceleration, 0, 7}, {"interclause_pause", cfg.InterclausePause, 0, 255},
		{"zero_count_min", cfg.ZeroCountMin, 2, 100},
	}
	for _, limit := range limits {
		if limit.value < limit.lower || limit.value > limit.upper {
			return config{}, fmt.Errorf("%s must be between %d and %d", limit.name, limit.lower, limit.upper)
		}
	}
	if cfg.UseRulex && cfg.rulexDictionaryPath() == "" {
		return config{}, errors.New("rulex_dictionary or data_path is required when use_rulex is enabled")
	}
	for _, table := range []map[string]string{cfg.Characters, cfg.SingleCharacters} {
		for key := range table {
			if utf8.RuneCountInString(key) != 1 || strings.ToLower(key) != key {
				return config{}, fmt.Errorf("character table key %q must be one lowercase character", key)
			}
		}
	}
	for key, value := range cfg.Dictionary {
		if !isRussianWord(key) || strings.ToLower(key) != key {
			return config{}, fmt.Errorf("dictionary key %q must be one lowercase Russian word", key)
		}
		// Newfon uses "+" after the stressed vowel; accept the combining acute
		// accent in user-provided pronunciations and normalise it once.
		cfg.Dictionary[key] = strings.ReplaceAll(value, "́", "+")
	}
	return cfg, nil
}

// rulexDictionaryPlaceholder is the legacy example value that some installed
// templates still carry. Blank values and this placeholder mean "unset".
const rulexDictionaryPlaceholder = "/PATH/TO/rulex.db"

func normalizeRulexDictionary(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" || value == rulexDictionaryPlaceholder {
		return ""
	}
	return value
}

// rulexDictionaryPath returns the dictionary file selected for Rulex lookups.
// An explicit rulex_dictionary wins over data_path; otherwise data_path names
// the directory that holds the catalog-managed Rulex tree (rulex/rulex.db)
// alongside its locale/ directory. It returns "" when neither is configured.
func (c config) rulexDictionaryPath() string {
	if explicit := normalizeRulexDictionary(c.RulexDictionary); explicit != "" {
		return explicit
	}
	if dataPath := strings.TrimSpace(c.DataPath); dataPath != "" {
		return filepath.Join(dataPath, "rulex", "rulex.db")
	}
	return ""
}

// outputRate is the rate of PCM emitted for every request, in Hz.
func (c config) outputRate() uint32 {
	return uint32(c.SampleRate)
}
