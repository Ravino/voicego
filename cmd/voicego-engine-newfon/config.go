//go:build linux && newfon && cgo

package main

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	enginesdk "voicego/pkg/sdk/engine"
)

type config struct {
	DefaultVoice            string            `toml:"default_voice"`
	SampleRate              int               `toml:"sample_rate"`
	InterpolationMultiplier int               `toml:"interpolation_multiplier"`
	InterpolationAlgorithm  string            `toml:"interpolation_algorithm"`
	Rate                    int               `toml:"rate"`
	Pitch                   int               `toml:"pitch"`
	Inflection              int               `toml:"inflection"`
	Acceleration            int               `toml:"acceleration"`
	InterclausePause        int               `toml:"interclause_pause"`
	ZeroCountMin            int               `toml:"zero_count_min"`
	LegacyRateAlgorithm     bool              `toml:"legacy_rate_algorithm"`
	DecimalPoint            bool              `toml:"decimal_point"`
	DecimalComma            bool              `toml:"decimal_comma"`
	UseRulex                bool              `toml:"use_rulex"`
	RulexDictionary         string            `toml:"rulex_dictionary"`
	Characters              map[string]string `toml:"characters"`
	SingleCharacters        map[string]string `toml:"single_characters"`
	Dictionary              map[string]string `toml:"dictionary"`
}

func defaultConfig() config {
	return config{
		DefaultVoice: voices[0].name, SampleRate: 10000,
		InterpolationMultiplier: 1, InterpolationAlgorithm: "linear",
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
	if extra := metadata.Undecoded(); len(extra) > 0 {
		return config{}, fmt.Errorf("unknown Newfon setting %s", extra[0])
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
		{"sample_rate", cfg.SampleRate, 8000, 16000}, {"rate", cfg.Rate, 0, 150},
		{"pitch", cfg.Pitch, 0, 100}, {"inflection", cfg.Inflection, 0, 100},
		{"acceleration", cfg.Acceleration, 0, 7}, {"interclause_pause", cfg.InterclausePause, 0, 255},
		{"zero_count_min", cfg.ZeroCountMin, 2, 100},
	}
	for _, limit := range limits {
		if limit.value < limit.lower || limit.value > limit.upper {
			return config{}, fmt.Errorf("%s must be between %d and %d", limit.name, limit.lower, limit.upper)
		}
	}
	switch cfg.InterpolationMultiplier {
	case 1, 2, 4:
	default:
		return config{}, errors.New("interpolation_multiplier must be 1, 2 or 4")
	}
	switch cfg.InterpolationAlgorithm {
	case "linear", "hold":
	default:
		return config{}, errors.New("interpolation_algorithm must be linear or hold")
	}
	if cfg.UseRulex && cfg.RulexDictionary == "" {
		return config{}, errors.New("rulex_dictionary is required when use_rulex is enabled")
	}
	for _, table := range []map[string]string{cfg.Characters, cfg.SingleCharacters} {
		for key := range table {
			if utf8.RuneCountInString(key) != 1 || strings.ToLower(key) != key {
				return config{}, fmt.Errorf("character table key %q must be one lowercase character", key)
			}
		}
	}
	for key := range cfg.Dictionary {
		if !isRussianWord(key) || strings.ToLower(key) != key {
			return config{}, fmt.Errorf("dictionary key %q must be one lowercase Russian word", key)
		}
	}
	return cfg, nil
}

func (c config) outputRate() uint32 {
	return uint32(c.SampleRate * c.InterpolationMultiplier)
}
