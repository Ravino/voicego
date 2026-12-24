package main

import (
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := parseConfig("")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultConfig()
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("parseConfig(\"\") = %#v, want %#v", cfg, want)
	}
	if cfg.SampleRate != 10000 || cfg.outputRate() != 10000 {
		t.Fatalf("default sample rate = %d / %d, want 10000", cfg.SampleRate, cfg.outputRate())
	}
	if cfg.DefaultVoice != "newfon-male-1" {
		t.Fatalf("default voice = %q", cfg.DefaultVoice)
	}
	if cfg.UseRulex {
		t.Fatal("Rulex must be opt-in by default")
	}
	if cfg.Characters["e"] != "е" || cfg.SingleCharacters["б"] != "бэ" {
		t.Fatalf("default tables missing: %#v %#v", cfg.Characters, cfg.SingleCharacters)
	}
}

func TestParseConfigAllFieldsAndTableMerge(t *testing.T) {
	cfg, err := parseConfig(`
default_voice = "NEWFON-FEMALE-2"
sample_rate = 96000
rate = 150
pitch = 100
inflection = 100
acceleration = 7
interclause_pause = 255
zero_count_min = 2
legacy_rate_algorithm = false
decimal_point = false
decimal_comma = false
use_rulex = true
rulex_dictionary = "/tmp/rulex.db"

[characters]
"@" = "собака"

[single_characters]
"@" = "ат"

[dictionary]
"молоко" = "мо́ло́ко"
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultVoice != "newfon-female-2" {
		t.Errorf("default_voice = %q, want canonical name", cfg.DefaultVoice)
	}
	if cfg.SampleRate != 96000 || cfg.outputRate() != 96000 {
		t.Errorf("sample_rate = %d / %d", cfg.SampleRate, cfg.outputRate())
	}
	if cfg.Rate != 150 || cfg.Pitch != 100 || cfg.Inflection != 100 ||
		cfg.Acceleration != 7 || cfg.InterclausePause != 255 || cfg.ZeroCountMin != 2 {
		t.Errorf("numeric settings not decoded: %+v", cfg)
	}
	if cfg.LegacyRateAlgorithm || cfg.DecimalPoint || cfg.DecimalComma {
		t.Errorf("boolean settings not decoded: %+v", cfg)
	}
	if !cfg.UseRulex || cfg.RulexDictionary != "/tmp/rulex.db" {
		t.Errorf("rulex settings = %v %q", cfg.UseRulex, cfg.RulexDictionary)
	}
	// [characters]/[single_characters] entries merge with defaults.
	if cfg.Characters["@"] != "собака" || cfg.Characters["e"] != "е" {
		t.Errorf("characters table not merged: %#v", cfg.Characters)
	}
	if cfg.SingleCharacters["@"] != "ат" || cfg.SingleCharacters["б"] != "бэ" {
		t.Errorf("single_characters table not merged: %#v", cfg.SingleCharacters)
	}
	if cfg.Dictionary["молоко"] != "мо+ло+ко" {
		t.Errorf("dictionary acute normalization = %q, want %q", cfg.Dictionary["молоко"], "мо+ло+ко")
	}
}

func TestParseConfigSampleRateBounds(t *testing.T) {
	for _, rate := range []int{8000, 10000, 96000} {
		cfg, err := parseConfig("sample_rate = " + strconv.Itoa(rate))
		if err != nil {
			t.Errorf("sample_rate %d rejected: %v", rate, err)
			continue
		}
		if cfg.SampleRate != rate || cfg.outputRate() != uint32(rate) {
			t.Errorf("sample_rate %d decoded as %d", rate, cfg.SampleRate)
		}
	}
	for _, rate := range []int{-1, 0, 7999, 96001} {
		if _, err := parseConfig("sample_rate = " + strconv.Itoa(rate)); err == nil {
			t.Errorf("invalid sample_rate %d accepted", rate)
		} else if !strings.Contains(err.Error(), "sample_rate") {
			t.Errorf("sample_rate %d error = %q, want mention of sample_rate", rate, err)
		}
	}
	if _, err := parseConfig("sample_rate = 10000.5"); err == nil {
		t.Fatal("non-integer sample_rate accepted")
	}
	if _, err := parseConfig(`sample_rate = "10000"`); err == nil {
		t.Fatal("string sample_rate accepted")
	}
}

func TestParseConfigRemovedInterpolationKeys(t *testing.T) {
	cases := []struct {
		key   string
		value string
	}{
		{"interpolation_multiplier", "4"},
		{"interpolation_algorithm", `"hold"`},
	}
	for _, tc := range cases {
		_, err := parseConfig("sample_rate = 16000\n" + tc.key + " = " + tc.value + "\n")
		if err == nil {
			t.Errorf("%s accepted", tc.key)
			continue
		}
		want := tc.key + " was removed; set sample_rate to the desired output rate"
		if err.Error() != want {
			t.Errorf("%s error = %q, want %q", tc.key, err, want)
		}
	}
}

func TestParseConfigUnknownSettings(t *testing.T) {
	for _, text := range []string{
		"unknown_option = 1\n",
		"[mystery]\nkey = \"value\"\n",
	} {
		_, err := parseConfig(text)
		if err == nil {
			t.Errorf("unknown setting %q accepted", text)
			continue
		}
		if !strings.Contains(err.Error(), "unknown Newfon setting") {
			t.Errorf("unknown setting error = %q", err)
		}
	}
}

func TestParseConfigValidationRanges(t *testing.T) {
	cases := []struct {
		line  string
		field string
	}{
		{"rate = -1", "rate"},
		{"rate = 151", "rate"},
		{"pitch = -1", "pitch"},
		{"pitch = 101", "pitch"},
		{"inflection = -1", "inflection"},
		{"inflection = 101", "inflection"},
		{"acceleration = -1", "acceleration"},
		{"acceleration = 8", "acceleration"},
		{"interclause_pause = -1", "interclause_pause"},
		{"interclause_pause = 256", "interclause_pause"},
		{"zero_count_min = 1", "zero_count_min"},
		{"zero_count_min = 101", "zero_count_min"},
	}
	for _, tc := range cases {
		_, err := parseConfig(tc.line)
		if err == nil {
			t.Errorf("%q accepted", tc.line)
			continue
		}
		if !strings.Contains(err.Error(), tc.field) {
			t.Errorf("%q error = %q, want field name", tc.line, err)
		}
	}
	// Lower bounds are accepted.
	if _, err := parseConfig("rate = 0\npitch = 0\ninflection = 0\nacceleration = 0\ninterclause_pause = 0\nzero_count_min = 2\n"); err != nil {
		t.Errorf("lower-bound values rejected: %v", err)
	}
}

func TestParseConfigVoiceAndRulexValidation(t *testing.T) {
	for _, text := range []string{
		`default_voice = "unknown-voice"`,
		`default_voice = ""`,
	} {
		if _, err := parseConfig(text); err == nil || !strings.Contains(err.Error(), "default_voice") {
			t.Errorf("%s: err = %v, want default_voice error", text, err)
		}
	}
	if _, err := parseConfig("use_rulex = true\n"); err == nil || !strings.Contains(err.Error(), "rulex_dictionary") {
		t.Errorf("use_rulex without dictionary: err = %v", err)
	}
	if _, err := parseConfig("use_rulex = true\nrulex_dictionary = \"\"\n"); err == nil || !strings.Contains(err.Error(), "rulex_dictionary") {
		t.Errorf("use_rulex with empty dictionary: err = %v", err)
	}
	for _, placeholder := range []string{"   ", "/PATH/TO/rulex.db", " /PATH/TO/rulex.db "} {
		text := "use_rulex = true\nrulex_dictionary = \"" + placeholder + "\"\n"
		if _, err := parseConfig(text); err == nil || !strings.Contains(err.Error(), "rulex_dictionary") ||
			!strings.Contains(err.Error(), "data_path") {
			t.Errorf("use_rulex with placeholder %q: err = %v", placeholder, err)
		}
	}
	if _, err := parseConfig("use_rulex = false\nrulex_dictionary = \"\"\n"); err != nil {
		t.Errorf("use_rulex=false rejected: %v", err)
	}
	if _, err := parseConfig("use_rulex = true\nrulex_dictionary = \"/x/rulex.db\"\n"); err != nil {
		t.Errorf("use_rulex with path rejected: %v", err)
	}
	for _, text := range []string{
		"use_rulex = true\nrulex_dictionary = \"rulex.db\"\n",
		"use_rulex = true\nrulex_dictionary = \"relative/rulex.db\"\n",
		"use_rulex = false\nrulex_dictionary = \"rulex.db\"\n",
	} {
		if _, err := parseConfig(text); err == nil || !strings.Contains(err.Error(), "rulex_dictionary") ||
			!strings.Contains(err.Error(), "absolute") {
			t.Errorf("relative rulex_dictionary accepted: %s: err = %v", text, err)
		}
	}
	if _, err := parseConfig("use_rulex = true\nrulex_dictionary = \" /x/rulex.db \"\n"); err != nil {
		t.Errorf("use_rulex with padded path rejected: %v", err)
	}
	if _, err := parseConfig("use_rulex = true\ndata_path = \"/data/newfon\"\n"); err != nil {
		t.Errorf("use_rulex with data_path rejected: %v", err)
	}
	if _, err := parseConfig("use_rulex = true\ndata_path = \"\"\nrulex_dictionary = \"\"\n"); err == nil ||
		!strings.Contains(err.Error(), "rulex_dictionary") || !strings.Contains(err.Error(), "data_path") {
		t.Errorf("use_rulex without data_path or dictionary: err = %v", err)
	}
}

func TestParseConfigDataPathResolution(t *testing.T) {
	cfg, err := parseConfig("data_path = \"/var/lib/voicego/data\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UseRulex || cfg.DataPath != "/var/lib/voicego/data" || cfg.RulexDictionary != "" {
		t.Fatalf("data_path config = %+v", cfg)
	}
	if got, want := cfg.rulexDictionaryPath(), "/var/lib/voicego/data/rulex/rulex.db"; got != want {
		t.Fatalf("data_path resolution = %q, want %q", got, want)
	}

	cfg, err = parseConfig(`
use_rulex = true
data_path = "/var/lib/voicego/data"
rulex_dictionary = "/manual/rulex.db"
`)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.rulexDictionaryPath(), "/manual/rulex.db"; got != want {
		t.Fatalf("explicit rulex_dictionary must win: got %q, want %q", got, want)
	}

	for _, legacy := range []string{`""`, `"   "`, `"/PATH/TO/rulex.db"`, `" /PATH/TO/rulex.db "`} {
		cfg, err = parseConfig(`
use_rulex = true
data_path = "  /var/lib/voicego/data  "
rulex_dictionary = ` + legacy + "\n")
		if err != nil {
			t.Fatalf("legacy rulex_dictionary %s rejected: %v", legacy, err)
		}
		if cfg.RulexDictionary != "" || cfg.DataPath != "/var/lib/voicego/data" {
			t.Fatalf("legacy %s normalized config = rulex_dictionary %q data_path %q",
				legacy, cfg.RulexDictionary, cfg.DataPath)
		}
		if got, want := cfg.rulexDictionaryPath(), "/var/lib/voicego/data/rulex/rulex.db"; got != want {
			t.Fatalf("legacy %s resolution = %q, want %q", legacy, got, want)
		}
	}

	// Manually constructed configs (not parsed) get the same normalization.
	direct := config{RulexDictionary: " /PATH/TO/rulex.db ", DataPath: " /var/lib/voicego/data "}
	if got, want := direct.rulexDictionaryPath(), "/var/lib/voicego/data/rulex/rulex.db"; got != want {
		t.Fatalf("direct placeholder resolution = %q, want %q", got, want)
	}

	cfg = defaultConfig()
	if cfg.DataPath != "" || cfg.rulexDictionaryPath() != "" {
		t.Fatalf("default data_path = %q path = %q, want empty", cfg.DataPath, cfg.rulexDictionaryPath())
	}
}

func TestParseConfigCharacterTableKeys(t *testing.T) {
	invalid := []struct {
		key string
	}{
		{`""`},
		{`"ab"`},
		{`"A"`},
		{`"Б"`},
	}
	for _, tc := range invalid {
		for _, section := range []string{"characters", "single_characters"} {
			text := "[" + section + "]\n" + tc.key + " = \"x\"\n"
			_, err := parseConfig(text)
			if err == nil {
				t.Errorf("%s key %s accepted", section, tc.key)
				continue
			}
			if !strings.Contains(err.Error(), "character table key") {
				t.Errorf("%s key %s error = %q", section, tc.key, err)
			}
		}
	}
	// Single lowercase non-letter characters are allowed in both tables.
	if _, err := parseConfig("[characters]\n\"!\" = \"восклицательный знак\"\n[single_characters]\n\"+\" = \"плюс\"\n"); err != nil {
		// "!" and "+" are punctuation with lowercase equal to themselves; the
		// parser only requires one lowercase rune, so this must be accepted.
		t.Fatalf("symbol table keys rejected: %v", err)
	}
	if _, err := parseConfig("[characters]\n\"ё\" = \"ё\"\n[single_characters]\n\"ё\" = \"ё\"\n"); err != nil {
		t.Fatalf("lowercase Cyrillic keys rejected: %v", err)
	}
}

// TestExampleConfigSafeDefaults pins the shipped example: it must be usable
// as-is, so Rulex stays disabled and the path keys are absent, letting the
// catalog binding seed data_path on install.
func TestExampleConfigSafeDefaults(t *testing.T) {
	data, err := os.ReadFile("newfon.example.toml")
	if err != nil {
		t.Fatalf("read newfon.example.toml: %v", err)
	}
	cfg, err := parseConfig(string(data))
	if err != nil {
		t.Fatalf("parse newfon.example.toml: %v", err)
	}
	if cfg.UseRulex {
		t.Fatal("newfon.example.toml enables use_rulex without a configured database")
	}
	if cfg.SampleRate != 10000 || cfg.DefaultVoice != "newfon-male-1" {
		t.Fatalf("example defaults = sample_rate %d default_voice %q", cfg.SampleRate, cfg.DefaultVoice)
	}
	if cfg.RulexDictionary != "" {
		t.Fatalf("example rulex_dictionary = %q, want empty default", cfg.RulexDictionary)
	}
	if cfg.DataPath != "" {
		t.Fatalf("example data_path = %q, want empty default", cfg.DataPath)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "data_path", "rulex_dictionary":
			t.Fatalf("newfon.example.toml must omit active %s key so catalog binding can seed data_path",
				strings.TrimSpace(key))
		}
	}
	if cfg.rulexDictionaryPath() != "" {
		t.Fatalf("example rulex path = %q, want empty", cfg.rulexDictionaryPath())
	}
}

func TestParseConfigDictionaryKeys(t *testing.T) {
	invalid := []string{`""`, `"Молоко"`, `"test"`, `"два слова"`, `"дом2"`, `"кто-то"`}
	for _, key := range invalid {
		text := "[dictionary]\n" + key + " = \"мо+локо\"\n"
		if _, err := parseConfig(text); err == nil {
			t.Errorf("invalid dictionary key %s accepted", key)
			continue
		} else if !strings.Contains(err.Error(), "dictionary key") {
			t.Errorf("dictionary key %s error = %q", key, err)
		}
	}
	cfg, err := parseConfig("[dictionary]\n\"ёжик\" = \"ё+жик\"\n\"молоко\" = \"мо́локо\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Dictionary["ёжик"] != "ё+жик" {
		t.Errorf("ёжик pronunciation = %q", cfg.Dictionary["ёжик"])
	}
	if cfg.Dictionary["молоко"] != "мо+локо" {
		t.Errorf("acute normalization = %q", cfg.Dictionary["молоко"])
	}
}
