package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoad_LegacyEspeakngFatalsAtStartup is the v2.0.2 owner-safety guard. A
// voicegod.toml that still references the renamed "espeakng" engine identifier
// (the v2.0.1-and-earlier wire) MUST fail Load with a copy-pasteable migration
// message — the blind owner debugging silent speech stalls through journald
// cannot diagnose a legacy-name drift without an unambiguous, frozen-format
// "your config is wrong, here's exactly what to change" message. This test
// asserts:
//
//  1. errors.Is(err, ErrLegacyEspeakngName) holds so callers (voicegod/main)
//     can special-case the print path WITHOUT wrapping it in their own prefix
//     (which would push the load-bearing "FATAL:" off the first stderr line).
//  2. The error message contains the FROZEN copy-pasteable block exactly —
//     line-for-line — so a recital of the message (e.g. spd-say reading it
//     aloud) survives any future cosmetic edit elsewhere.
//  3. Every offending TOML path is identified by line so an operator can
//     correlate the hit against their config.
func TestLoad_LegacyEspeakngFatalsAtStartup(t *testing.T) {
	const cfg = `
[server]
log_level = "info"

[transports.unix]
enabled = true
path = "/tmp/voicego-legacy-test.sock"

[defaults]
engine        = "espeakng"
language      = "en"
voice         = "en"
output_module = "alsa"

[engines]
plugin_dir = "/usr/libexec/voicego"

[[engines.engine]]
name     = "espeakng"
load     = "eager"
config   = "/etc/voicego/engines/espeakng.toml"
`
	dir := t.TempDir()
	path := filepath.Join(dir, "voicegod.toml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write tmp config: %v", err)
	}

	_, err := Load(t.Context(), path)
	if err == nil {
		t.Fatalf("Load: want non-nil error for legacy 'espeakng' name; got nil")
	}
	if !errors.Is(err, ErrLegacyEspeakngName) {
		t.Fatalf("Load: want errors.Is == ErrLegacyEspeakngName; got %T %v", err, err)
	}

	msg := err.Error()
	// The FROZEN migration block must appear verbatim.
	wantSubstrings := []string{
		"FATAL: engine name 'espeakng' renamed to 'espeak-ng' in voicego v2.0.2.",
		"Update your voicegod.toml:",
		`[defaults] engine = "espeak-ng"`,
		`[[engines.engine]] name = "espeak-ng"`,
		"See CHANGELOG.md for migration details.",
	}
	for _, s := range wantSubstrings {
		if !strings.Contains(msg, s) {
			t.Errorf("Load error missing FROZEN migration substring %q\nfull message:\n%s", s, msg)
		}
	}
	// Both offending paths must be listed so the operator can grep the file.
	if !strings.Contains(msg, "defaults.engine") {
		t.Errorf("Load error missing offending path 'defaults.engine'; got:\n%s", msg)
	}
	if !strings.Contains(msg, "engines.engine[0].name") {
		t.Errorf("Load error missing offending path 'engines.engine[0].name'; got:\n%s", msg)
	}
}

// TestLoad_LegacyEspeakngDefaultsOnly catches the half-migrated config where
// only defaults.engine is stale (the [[engines.engine]] list was already
// updated). The FATAL must still fire so the operator is not left wondering
// why their default routing is silently broken.
func TestLoad_LegacyEspeakngDefaultsOnly(t *testing.T) {
	const cfg = `
[transports.unix]
enabled = true
path = "/tmp/voicego-half-test.sock"

[defaults]
engine        = "espeakng"
output_module = "alsa"

[engines]
plugin_dir = "/usr/libexec/voicego"

[[engines.engine]]
name     = "espeak-ng"
load     = "eager"
config   = "/etc/voicego/engines/espeak-ng.toml"
`
	dir := t.TempDir()
	path := filepath.Join(dir, "voicegod.toml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write tmp config: %v", err)
	}
	_, err := Load(t.Context(), path)
	if !errors.Is(err, ErrLegacyEspeakngName) {
		t.Fatalf("Load: want errors.Is == ErrLegacyEspeakngName; got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "defaults.engine") {
		t.Errorf("expected defaults.engine to be flagged; got:\n%s", err.Error())
	}
}

// TestLoad_LegacyEspeakngEngineEntryOnly catches the other half-migrated
// config: defaults.engine is updated but the [[engines.engine]] entry still
// uses the legacy name. The FATAL must still fire — the engine entry's name
// is the supervisor's binary-discovery key, so a stale value will fail to
// resolve any plugin.
func TestLoad_LegacyEspeakngEngineEntryOnly(t *testing.T) {
	const cfg = `
[transports.unix]
enabled = true
path = "/tmp/voicego-half-test.sock"

[defaults]
engine        = "espeak-ng"
output_module = "alsa"

[engines]
plugin_dir = "/usr/libexec/voicego"

[[engines.engine]]
name     = "espeakng"
load     = "eager"
config   = "/etc/voicego/engines/espeak-ng.toml"
`
	dir := t.TempDir()
	path := filepath.Join(dir, "voicegod.toml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write tmp config: %v", err)
	}
	_, err := Load(t.Context(), path)
	if !errors.Is(err, ErrLegacyEspeakngName) {
		t.Fatalf("Load: want errors.Is == ErrLegacyEspeakngName; got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "engines.engine[0].name") {
		t.Errorf("expected engines.engine[0].name to be flagged; got:\n%s", err.Error())
	}
}

// TestLoad_CanonicalEspeakNgLoadsSilently is the positive twin: a config that
// uses the v2.0.2 canonical "espeak-ng" identifier (with hyphen) Loads
// cleanly. The legacy detector MUST be a STRICT equality check against the
// pre-rename string, not a fuzzy substring match — "espeak-ng" contains
// "espeak" and "ng" but is NOT "espeakng".
func TestLoad_CanonicalEspeakNgLoadsSilently(t *testing.T) {
	tmpDir := t.TempDir()
	plugCfg := filepath.Join(tmpDir, "espeak-ng.toml")
	if err := os.WriteFile(plugCfg, []byte("default_voice = \"en\"\n"), 0o600); err != nil {
		t.Fatalf("write plugin config: %v", err)
	}

	rootCfg := `
[transports.unix]
enabled = true
path = "/tmp/voicego-positive-test.sock"

[defaults]
engine        = "espeak-ng"
output_module = "alsa"

[engines]
plugin_dir = "/usr/libexec/voicego"

[[engines.engine]]
name     = "espeak-ng"
load     = "eager"
config   = "` + plugCfg + `"
`
	rootPath := filepath.Join(tmpDir, "voicegod.toml")
	if err := os.WriteFile(rootPath, []byte(rootCfg), 0o600); err != nil {
		t.Fatalf("write root config: %v", err)
	}

	loaded, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("Load: want nil error for canonical 'espeak-ng' name; got %v", err)
	}
	if loaded.Root.Defaults.Engine != "espeak-ng" {
		t.Errorf("defaults.engine = %q, want \"espeak-ng\"", loaded.Root.Defaults.Engine)
	}
	if len(loaded.Root.Engines.Engine) != 1 || loaded.Root.Engines.Engine[0].Name != "espeak-ng" {
		t.Errorf("engines.engine = %+v, want one entry with name \"espeak-ng\"", loaded.Root.Engines.Engine)
	}
}
