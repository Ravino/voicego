// Package fakeengine is the reusable, pure-Go fake engine plugin fixture for
// voicego test harnesses (ADR-0017 §11). It is built as the binary
// voicego-engine-fake (cmd/voicego-engine-fake) and speaks the normal engine
// plugin protocol via pkg/sdk/engine: hashicorp/go-plugin gRPC, magic-cookie
// handshake, GetInfo/ListLanguages/ListVoices/Validate/Synthesize/Cancel/
// Shutdown. It links no TTS library and emits silence PCM.
//
// It complements cmd/voicego-engine-stub with the harness-specific knobs the
// ADR-0017 tests need:
//
//   - config echo: writes a JSON report (PID, exe, argv0, VOICEGO_PLUGIN_CONFIG
//     path/presence/size/sha256, effective mode/name/voices) atomically to
//     echo_path or $VOICEGO_FAKE_ECHO_PATH, proving the host staged the exact
//     config bytes and wired VOICEGO_PLUGIN_CONFIG correctly.
//   - spawn marker: touches spawn_marker or $VOICEGO_FAKE_SPAWN_MARKER at process
//     start, so lazy-spawn tests can assert an engine was (not) started without
//     relying on timing.
//   - slow/hanging handshake: handshake_delay blocks before serving; with
//     handshake_hang the plugin never serves and must be bounded-killed by the
//     supervisor's handshake timeout.
//   - catalog failure: mode="catalog_fail" fails ListLanguages or ListVoices
//     (catalog_fail_at) with a gRPC error.
//   - validate failure: mode="validate_fail" returns Validate.valid=false.
//   - name mismatch: name="other" advertises an EngineInfo.name different from
//     the binary name (voicego-engine-<name>) → supervisor EXCLUDED.
//   - crash on synth: mode="crash_on_synth" os.Exit(2) on the Nth Synthesize
//     (crash_on_synth_n, default 1). NOTE: eager engines are warmed up by the
//     supervisor with one Synthesize call immediately after READY, so use
//     crash_on_synth_n=2 (or load="lazy") to crash on the first user utterance.
//   - long synth: mode="long_synth" streams silence paced by
//     long_synth_chunk_interval for long_synth_duration ("0s" = until canceled)
//     for drain/cancel/stop tests. Use load="lazy" so boot warmup does not block
//     on it.
//
// The TOML config is read from VOICEGO_PLUGIN_CONFIG as usual; an unset variable
// yields the default normal-catalog behaviour. The package is test-only and is
// never part of release artifacts.
package fakeengine

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// Modes accepted by Config.Mode.
const (
	ModeNormal       = "normal"
	ModeCatalogFail  = "catalog_fail"
	ModeValidateFail = "validate_fail"
	ModeCrashOnSynth = "crash_on_synth"
	ModeLongSynth    = "long_synth"
)

// Env overrides for the file paths. A non-empty env value wins over the
// corresponding config field. Both variables survive the supervisor's plugin
// environment sanitizer (it strips VOICEGO_ENGINE_*, VOICEGO_PLUGIN_*, PLUGIN_*,
// LISTEN_*, NOTIFY_SOCKET and WATCHDOG_*).
const (
	EchoEnv        = "VOICEGO_FAKE_ECHO_PATH"
	SpawnMarkerEnv = "VOICEGO_FAKE_SPAWN_MARKER"
)

// VoiceConfig is one voice advertised by the fake engine.
type VoiceConfig struct {
	Name       string `toml:"name" json:"name"`
	Language   string `toml:"language" json:"language"`
	Variant    string `toml:"variant,omitempty" json:"variant,omitempty"`
	Gender     string `toml:"gender,omitempty" json:"gender,omitempty"`
	SampleRate uint32 `toml:"sample_rate,omitempty" json:"sample_rate,omitempty"`
}

// Config is the fake engine's own TOML schema (the plugin owns it; the host
// never parses it). Empty fields take documented defaults.
type Config struct {
	// Mode: normal (default), catalog_fail, validate_fail, crash_on_synth,
	// long_synth.
	Mode string `toml:"mode,omitempty"`

	// Name overrides EngineInfo.name. Empty derives "fake" from the binary
	// basename voicego-engine-fake; install under voicego-engine-<name> to
	// derive another name. Set a different value to exercise the handshake
	// name-mismatch exclusion.
	Name string `toml:"name,omitempty"`

	// Voices advertised by the catalog. Empty selects two defaults
	// (fake-en-us/en-US, fake-en-gb/en-GB).
	Voices []VoiceConfig `toml:"voices,omitempty"`

	// SampleRate is the emitted PCM rate and the default voice sample rate.
	// Default 22050.
	SampleRate uint32 `toml:"sample_rate,omitempty"`

	// Format is "s16le" (default) or "f32le".
	Format string `toml:"format,omitempty"`

	// HandshakeDelay sleeps before serving, delaying the go-plugin handshake.
	// Go duration string; default 0.
	HandshakeDelay string `toml:"handshake_delay,omitempty"`

	// HandshakeHang never serves (blocks until the supervisor kills the
	// process on handshake timeout). Test-only.
	HandshakeHang bool `toml:"handshake_hang,omitempty"`

	// CatalogFailAt selects which catalog RPC fails in mode=catalog_fail:
	// "voices" (default) or "languages".
	CatalogFailAt string `toml:"catalog_fail_at,omitempty"`

	// CatalogError is the gRPC status code name returned on catalog failure
	// (INTERNAL, UNAVAILABLE, ...). Default INTERNAL.
	CatalogError string `toml:"catalog_error,omitempty"`

	// CrashOnSynthN: in mode=crash_on_synth, os.Exit(2) on the Nth and later
	// Synthesize calls. Default 1 (the first call). Eager warmup counts as the
	// first call.
	CrashOnSynthN int `toml:"crash_on_synth_n,omitempty"`

	// DurationPerChar and MinDuration size normal-mode silence PCM from the
	// request text. Go duration strings; defaults 10ms and 60ms.
	DurationPerChar string `toml:"duration_per_char,omitempty"`
	MinDuration     string `toml:"min_duration,omitempty"`

	// LongSynthDuration bounds mode=long_synth ("0s" = stream until canceled).
	// Default 30s.
	LongSynthDuration string `toml:"long_synth_duration,omitempty"`
	// LongSynthChunkInterval paces long_synth PCM writes. Default 20ms.
	LongSynthChunkInterval string `toml:"long_synth_chunk_interval,omitempty"`

	// StartMarker is an optional path written (best-effort) with the utterance
	// ID when Synthesize starts. Test synchronization only.
	StartMarker string `toml:"start_marker,omitempty"`

	// SpawnMarker is an optional path written after config validation and before
	// echo/handshake/serve. Test synchronization only; SpawnMarkerEnv overrides.
	SpawnMarker string `toml:"spawn_marker,omitempty"`

	// EchoPath is an optional path for the JSON config-echo report written at
	// process start before any handshake delay/hang. EchoEnv overrides.
	EchoPath string `toml:"echo_path,omitempty"`
}

// DefaultVoices returns the default fake catalog voices.
func DefaultVoices() []VoiceConfig {
	return []VoiceConfig{
		{Name: "fake-en-us", Language: "en-US", Gender: "female"},
		{Name: "fake-en-gb", Language: "en-GB", Gender: "male"},
	}
}

// ParseConfig decodes TOML config bytes over the defaults (an empty slice yields
// all defaults).
func ParseConfig(data []byte) (Config, error) {
	var c Config
	if len(bytes.TrimSpace(data)) > 0 {
		if _, err := toml.Decode(string(data), &c); err != nil {
			return Config{}, fmt.Errorf("fake: parsing config: %w", err)
		}
	}
	return c, nil
}

// LoadConfigFile reads and decodes a config file. An empty path returns the
// default Config.
func LoadConfigFile(path string) (Config, error) {
	if path == "" {
		return Config{}, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // test-owned config path from VOICEGO_PLUGIN_CONFIG
	if err != nil {
		return Config{}, fmt.Errorf("fake: read config %q: %w", path, err)
	}
	return ParseConfig(data)
}

// TOML encodes the Config as TOML (only non-zero fields). Useful for writing
// test fixtures with WriteFakeEngineConfig.
func (c Config) TOML() (string, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return "", fmt.Errorf("fake: encode config: %w", err)
	}
	return buf.String(), nil
}

// parsed is the validated, type-converted config used by the engine.
type parsed struct {
	mode            string
	name            string
	voices          []VoiceConfig
	sampleRate      uint32
	format          enginev1.PCMFormat
	bytesPerSample  int
	handshakeDelay  time.Duration
	handshakeHang   bool
	catalogFailAt   string
	catalogError    string
	crashOnSynthN   int
	durationPerChar time.Duration
	minDuration     time.Duration
	longDuration    time.Duration
	longChunkEvery  time.Duration
	startMarker     string
	spawnMarker     string
	echoPath        string
}

func parseConfig(c Config) (*parsed, error) {
	p := &parsed{
		mode:          strings.ToLower(strings.TrimSpace(orDefault(c.Mode, ModeNormal))),
		name:          orDefault(strings.TrimSpace(c.Name), defaultEngineName()),
		sampleRate:    orDefaultU32(c.SampleRate, 22050),
		crashOnSynthN: orDefaultInt(c.CrashOnSynthN, 1),
		catalogFailAt: strings.ToLower(strings.TrimSpace(orDefault(c.CatalogFailAt, "voices"))),
		catalogError:  strings.ToUpper(strings.TrimSpace(orDefault(c.CatalogError, "INTERNAL"))),
		handshakeHang: c.HandshakeHang,
		startMarker:   c.StartMarker,
		spawnMarker:   orDefault(strings.TrimSpace(os.Getenv(SpawnMarkerEnv)), c.SpawnMarker),
		echoPath:      orDefault(strings.TrimSpace(os.Getenv(EchoEnv)), c.EchoPath),
	}
	if p.sampleRate == 0 || p.sampleRate > 192000 {
		return nil, fmt.Errorf("fake: sample_rate %d out of range (1..192000)", p.sampleRate)
	}
	switch p.mode {
	case ModeNormal, ModeCatalogFail, ModeValidateFail, ModeCrashOnSynth, ModeLongSynth:
	default:
		return nil, fmt.Errorf("fake: unknown mode %q (want normal|catalog_fail|validate_fail|crash_on_synth|long_synth)", c.Mode)
	}
	switch strings.ToLower(orDefault(strings.TrimSpace(c.Format), "s16le")) {
	case "s16le":
		p.format = enginev1.PCMFormat_PCM_S16LE
		p.bytesPerSample = 2
	case "f32le":
		p.format = enginev1.PCMFormat_PCM_F32LE
		p.bytesPerSample = 4
	default:
		return nil, fmt.Errorf("fake: unknown format %q (want s16le|f32le)", c.Format)
	}
	switch p.catalogFailAt {
	case "voices", "languages":
	default:
		return nil, fmt.Errorf("fake: unknown catalog_fail_at %q (want voices|languages)", c.CatalogFailAt)
	}
	voices := c.Voices
	if len(voices) == 0 {
		voices = DefaultVoices()
	}
	// Voice names are unique per (canonical BCP-47 language, exact name),
	// matching the engine catalog contract (ADR-0018).
	seen := make(map[[2]string]int, len(voices))
	p.voices = make([]VoiceConfig, 0, len(voices))
	for i, v := range voices {
		v.Name = strings.TrimSpace(v.Name)
		v.Language = strings.TrimSpace(v.Language)
		if v.Name == "" || v.Language == "" {
			return nil, fmt.Errorf("fake: voice[%d] requires name and language", i)
		}
		key := [2]string{apitypes.NormalizeLanguageTag(v.Language), v.Name}
		if prev, dup := seen[key]; dup {
			return nil, fmt.Errorf("fake: duplicate voice name %q for language %q (voice[%d] duplicates voice[%d])", v.Name, key[0], i, prev)
		}
		seen[key] = i
		if v.SampleRate == 0 {
			v.SampleRate = p.sampleRate
		}
		p.voices = append(p.voices, v)
	}

	var err error
	if p.handshakeDelay, err = parseDur("handshake_delay", c.HandshakeDelay, 0); err != nil {
		return nil, err
	}
	if p.handshakeDelay < 0 {
		return nil, fmt.Errorf("fake: handshake_delay must not be negative")
	}
	if p.durationPerChar, err = parseDur("duration_per_char", c.DurationPerChar, 10*time.Millisecond); err != nil {
		return nil, err
	}
	if p.minDuration, err = parseDur("min_duration", c.MinDuration, 60*time.Millisecond); err != nil {
		return nil, err
	}
	if p.longDuration, err = parseDur("long_synth_duration", c.LongSynthDuration, 30*time.Second); err != nil {
		return nil, err
	}
	if p.longDuration < 0 {
		return nil, fmt.Errorf("fake: long_synth_duration must not be negative")
	}
	if p.longChunkEvery, err = parseDur("long_synth_chunk_interval", c.LongSynthChunkInterval, 20*time.Millisecond); err != nil {
		return nil, err
	}
	if p.longChunkEvery <= 0 {
		return nil, fmt.Errorf("fake: long_synth_chunk_interval must be positive")
	}
	return p, nil
}

// defaultEngineName derives the engine name from the binary basename:
// voicego-engine-<name> -> <name>; otherwise "fake".
func defaultEngineName() string {
	base := filepath.Base(os.Args[0])
	if n, ok := strings.CutPrefix(base, "voicego-engine-"); ok && n != "" {
		return n
	}
	return "fake"
}

func parseDur(field, value string, def time.Duration) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return def, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("fake: %s %q: %w", field, value, err)
	}
	return d, nil
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func orDefaultInt(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

func orDefaultU32(v, def uint32) uint32 {
	if v == 0 {
		return def
	}
	return v
}
