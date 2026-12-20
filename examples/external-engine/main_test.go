package main

import (
	"os"
	"strings"
	"testing"

	"voicego/pkg/sdk/engine/enginetest"
)

func TestConformanceDefaultConfig(t *testing.T) {
	enginetest.CheckEngine(t, &helloEngine{cfg: defaultConfig()})
}

func TestConformanceSampleConfig(t *testing.T) {
	data, err := os.ReadFile("hello.toml")
	if err != nil {
		t.Fatalf("read sample config: %v", err)
	}
	cfg, err := parseConfig(data)
	if err != nil {
		t.Fatalf("parse sample config: %v", err)
	}
	enginetest.CheckEngine(t, &helloEngine{cfg: cfg})
}

func TestParseConfig(t *testing.T) {
	cfg, err := parseConfig([]byte("# comment\n\nsample_rate = 44100\nduration_ms = 250 # trailing comment is not supported\n"))
	if err == nil {
		// "250 # trailing comment" is not a number: must be rejected loudly.
		t.Fatalf("parseConfig accepted a value with trailing comment: %+v", cfg)
	}
	cfg, err = parseConfig([]byte("sample_rate = \"16000\"\nduration_ms = '40'\n"))
	if err != nil {
		t.Fatalf("parseConfig quoted values: %v", err)
	}
	if cfg.SampleRate != 16000 || cfg.DurationMS != 40 {
		t.Fatalf("parseConfig = %+v, want {16000 40}", cfg)
	}
	for _, bad := range []string{
		"sample_rate = 0\n",
		"sample_rate = abc\n",
		"duration_ms = 0\n",
		"unknown = 1\n",
		"no equals sign\n",
	} {
		if _, err := parseConfig([]byte(bad)); err == nil || !strings.Contains(err.Error(), "line 1") {
			t.Errorf("parseConfig(%q) error = %v, want line-1 diagnostic", bad, err)
		}
	}
}
