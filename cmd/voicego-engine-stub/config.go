package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	enginev1 "voicego/pkg/api/engine/v1"
)

// defaultEngineName derives the advertised EngineInfo.name from the stub's own
// binary basename: "voicego-engine-<name>" → "<name>" (SPEC_V2 §4.1, the
// host's §3-step-3 name-match check). This lets one stub binary back several
// engines (installed/symlinked under different voicego-engine-<name> names)
// without each needing a name= override. Falls back to "stub" if the binary is
// not named with the prefix (e.g. a bare `go run`).
func defaultEngineName() string {
	base := filepath.Base(os.Args[0])
	if n, ok := strings.CutPrefix(base, "voicego-engine-"); ok && n != "" {
		return n
	}
	return "stub"
}

// Config is the stub engine's OWN config schema (SPEC_V2 §5.2 — the plugin owns
// its config entirely; voicegod never parses this). It is read from the path in
// VOICEGO_PLUGIN_CONFIG (§4.6) as TOML. Every field has a default so an empty /
// absent file yields the "normal silence" behaviour (the §11 default mode).
//
// These are the exact §11 configurable behaviours that let the stub stand in for
// every lifecycle/streaming/error scenario the 4.x integration harness needs,
// deterministically and with no TTS library.
type Config struct {
	// Mode selects the behaviour (SPEC_V2 §11). Default "silence".
	//   silence        — stream silence PCM sized from len(text) (default).
	//   crash_on_synth — os.Exit on the Nth Synthesize (CrashOnSynthN) → CRASHED.
	//   crash_on_init  — panic during config-read/GetInfo → HANDSHAKING fail.
	//   slow_synth     — delay the first chunk by FirstChunkDelay.
	//   error_synth    — return ErrorCode gRPC status mid-stream → §1.6 502.
	//   validate_fail  — Validate returns valid=false → cascade exclude.
	Mode string `toml:"mode"`

	// CrashOnSynthN: for mode=crash_on_synth, abort on the Nth Synthesize call
	// (1 = first). Default 1.
	CrashOnSynthN int `toml:"crash_on_synth_n"`

	// FirstChunkDelay: for mode=slow_synth, delay before the first chunk.
	// Parsed as a Go duration string ("500ms"). Default 500ms.
	FirstChunkDelay string `toml:"first_chunk_delay"`

	// StartMarker: optional file path (test synchronization only). When set,
	// Synthesize creates/truncates it at entry before any mode delay/chunk, so
	// a test can deterministically wait until an utterance is in flight before
	// issuing STOP/CANCEL. Best-effort; never changes synthesis behaviour.
	StartMarker string `toml:"start_marker"`

	// ErrorCode: for mode=error_synth, the gRPC status code name to return
	// ("INTERNAL", "INVALID_ARGUMENT", "UNAVAILABLE", ...). Default "INTERNAL".
	ErrorCode string `toml:"error_code"`

	// SampleRate: emitted PCM rate in Hz (SPEC_V2 §11 — 16000/22050/24000 to
	// exercise the per-chunk-rate → sink-resample contract, §2.1). Default 22050.
	SampleRate uint32 `toml:"sample_rate"`

	// Channels: emitted channel count. Default 1 (mono; all current engines).
	Channels uint32 `toml:"channels"`

	// Format: "s16le" (default) or "f32le" (SPEC_V2 §11, §1.4).
	Format string `toml:"format"`

	// DurationPerChar: silence duration contributed by each text character, as a
	// Go duration string. The total utterance is len(text)*DurationPerChar
	// (deterministic, §11). Default "10ms".
	DurationPerChar string `toml:"duration_per_char"`

	// MinDuration: floor on the total silence duration (so empty/short text
	// still produces a couple of chunks). Default "60ms".
	MinDuration string `toml:"min_duration"`

	// EmitMarks: if true, inject IndexMark events at the Marks positions
	// (SPEC_V2 §11, §2.4 → SSIP 700).
	EmitMarks bool `toml:"emit_marks"`

	// Marks: "name@offset" entries, offset a Go duration into the utterance
	// (e.g. "m1@100ms"). Used when EmitMarks is true.
	Marks []string `toml:"marks"`

	// IgnoreCancel: if true, the Cancel RPC returns accepted=false and the synth
	// loop only stops on stream-context cancel (SPEC_V2 §11, §2.3 dual mechanism).
	IgnoreCancel bool `toml:"ignore_cancel"`

	// ProtocolMajor / ProtocolMinor: advertise a chosen version to exercise
	// §4.4 negotiation/mismatch. 0 => use the contract defaults.
	ProtocolMajor uint32 `toml:"protocol_major"`
	ProtocolMinor uint32 `toml:"protocol_minor"`

	// Punctuation: plugin default punctuation mode reported as
	// EngineInfo.default_punctuation (v1.3/ProtocolMinor 3) and used for host
	// GET PUNCTUATION before an explicit SET. Canonical none|some|most|all;
	// default "none".
	Punctuation string `toml:"punctuation"`

	// Capability knobs (v2.4/contract 1.3). All are pointers so an unset value
	// keeps the documented default; each maps to the same-named
	// enginev1.Capabilities boolean. Defaults:
	//
	//	reentrant (reentrant_synthesis) = true
	//	supports_cancel                 = true
	//	supports_index_marks            = true
	//	supports_ssml                   = false
	//	supports_progress               = true
	//	supports_punctuation            = false
	//	supports_cap_let_recogn         = false
	//	supports_pitch_range            = false
	//	supports_voice_type             = false
	//	supports_spelling               = false
	//
	// Integration tests flip these to exercise host capability enforcement
	// without code changes.

	// Reentrant: advertised reentrant_synthesis capability (SPEC_V2 §11, §1.3).
	// Pointer so an unset value defaults to true; set false to exercise host
	// serialisation.
	Reentrant *bool `toml:"reentrant"`

	// ReentrantSynthesis is an alias for Reentrant (the contract field name);
	// Reentrant wins when both are set.
	ReentrantSynthesis *bool `toml:"reentrant_synthesis"`

	// SupportsCancel: advertised supports_cancel capability. Pointer; default
	// true.
	SupportsCancel *bool `toml:"supports_cancel"`

	// SupportsIndexMarks: advertised supports_index_marks. Default true.
	SupportsIndexMarks *bool `toml:"supports_index_marks"`

	// SupportsSsml: advertised supports_ssml. Default false.
	SupportsSsml *bool `toml:"supports_ssml"`

	// SupportsProgress: advertised supports_progress. Default true.
	SupportsProgress *bool `toml:"supports_progress"`

	// SupportsPunctuation: advertised supports_punctuation (advisory). Default
	// false.
	SupportsPunctuation *bool `toml:"supports_punctuation"`

	// SupportsCapLetRecogn: advertised supports_cap_let_recogn (advisory).
	// Default false.
	SupportsCapLetRecogn *bool `toml:"supports_cap_let_recogn"`

	// SupportsPitchRange: advertised supports_pitch_range (advisory). Default
	// false.
	SupportsPitchRange *bool `toml:"supports_pitch_range"`

	// SupportsVoiceType: advertised supports_voice_type. Default false.
	SupportsVoiceType *bool `toml:"supports_voice_type"`

	// SupportsSpelling: advertised supports_spelling. Default false.
	SupportsSpelling *bool `toml:"supports_spelling"`

	// Name overrides the advertised EngineInfo.name (default "stub"). Used to
	// exercise the binary<name> ≠ EngineInfo.name mismatch (→ EXCLUDED, §3
	// step 3) by setting it to something other than the binary's <name>.
	Name string `toml:"name"`

	// CrashMarker realises the SPEC_V2 §11 "dead_after_restarts" scenario
	// deterministically using only config (no out-of-band process killing). If
	// set to a writable path:
	//   - On startup, if the marker file ALREADY exists, the process exits
	//     immediately (a failed handshake) — so every RESPAWN fails.
	//   - On the FIRST startup (marker absent) the process creates the marker,
	//     comes up READY, and then exits after CrashAfter (the first crash).
	// Net effect: spawn → READY → crash; respawn → fail handshake ×5 → the
	// supervisor marks the engine DEAD (§6), exercising 503 ERR ENGINE_DEAD.
	CrashMarker string `toml:"crash_marker"`

	// CrashAfter is how long the FIRST (marker-creating) process stays READY
	// before exiting, when CrashMarker is set. Go duration string. Default
	// "50ms".
	CrashAfter string `toml:"crash_after"`

	// ShutdownDelay simulates a plugin that takes a long time to respond to the
	// Shutdown RPC (SPEC_V2 §11 "slow_shutdown"). The Shutdown handler sleeps
	// for this duration (respecting the request ctx) before returning. Used to
	// exercise the supervisor's ShutdownRPCTimeout + Kill fallback path
	// (§3 step 5). Go duration string. Default "" (no delay).
	ShutdownDelay string `toml:"shutdown_delay"`

	// HangOnShutdown simulates a plugin whose Shutdown RPC never returns
	// (SPEC_V2 §11 "hang_on_shutdown"). The handler blocks indefinitely on the
	// request ctx, exercising the supervisor's hard kill fallback. Default false.
	HangOnShutdown bool `toml:"hang_on_shutdown"`

	// v2.0.3 (Bug #6): per-config defaults reported in EngineInfo so voicegod's
	// catalog-aware fallback at SPEAK time can substitute these when a client
	// requests a voice/language outside this plugin's catalog. The stub exposes
	// these knobs so integration tests can exercise the host-side fallback path.
	// Both default to empty ("no override; voicegod falls back to its global
	// [defaults] section"), matching v1.0 plugins.
	DefaultVoice    string `toml:"default_voice"`
	DefaultLanguage string `toml:"default_language"`
}

// parsed holds the validated, type-converted config.
type parsed struct {
	mode                 string
	crashOnSynthN        int
	firstChunkDelay      time.Duration
	startMarker          string
	errorCode            string
	sampleRate           uint32
	channels             uint32
	format               enginev1.PCMFormat
	durationPerChar      time.Duration
	minDuration          time.Duration
	emitMarks            bool
	marks                []mark
	ignoreCancel         bool
	protoMajor           uint32
	protoMinor           uint32
	reentrant            bool
	supportsCancel       bool
	supportsIndexMarks   bool
	supportsSsml         bool
	supportsProgress     bool
	supportsPunctuation  bool
	supportsCapLetRecogn bool
	supportsPitchRange   bool
	supportsVoiceType    bool
	supportsSpelling     bool
	defaultPunctuation   string
	name                 string
	crashMarker          string
	crashAfter           time.Duration
	shutdownDelay        time.Duration
	hangOnShutdown       bool
	defaultVoice         string
	defaultLanguage      string
}

type mark struct {
	name   string
	offset time.Duration
}

// loadConfig reads + parses the stub's config from the given path (the
// VOICEGO_PLUGIN_CONFIG value, §4.6). An empty path yields all defaults (the
// stub is runnable with no config for the trivial silence case). The stub owns
// this schema; voicegod never sees it (§5.2).
func loadConfig(path string) (*parsed, error) {
	c := Config{}
	if path != "" {
		if _, err := toml.DecodeFile(path, &c); err != nil {
			return nil, fmt.Errorf("stub: parsing config %q: %w", path, err)
		}
	}
	return c.normalize()
}

func (c Config) normalize() (*parsed, error) {
	p := &parsed{
		mode:                 strings.ToLower(orDefault(c.Mode, "silence")),
		crashOnSynthN:        orDefaultInt(c.CrashOnSynthN, 1),
		errorCode:            strings.ToUpper(orDefault(c.ErrorCode, "INTERNAL")),
		sampleRate:           orDefaultU32(c.SampleRate, 22050),
		channels:             orDefaultU32(c.Channels, 1),
		emitMarks:            c.EmitMarks,
		ignoreCancel:         c.IgnoreCancel,
		protoMajor:           orDefaultU32(c.ProtocolMajor, enginev1.ProtocolVersion),
		protoMinor:           c.ProtocolMinor, // 0 is a valid minor; do not default-up
		reentrant:            boolOr(c.Reentrant, boolOr(c.ReentrantSynthesis, true)),
		supportsCancel:       boolOr(c.SupportsCancel, true),
		supportsIndexMarks:   boolOr(c.SupportsIndexMarks, true),
		supportsSsml:         boolOr(c.SupportsSsml, false),
		supportsProgress:     boolOr(c.SupportsProgress, true),
		supportsPunctuation:  boolOr(c.SupportsPunctuation, false),
		supportsCapLetRecogn: boolOr(c.SupportsCapLetRecogn, false),
		supportsPitchRange:   boolOr(c.SupportsPitchRange, false),
		supportsVoiceType:    boolOr(c.SupportsVoiceType, false),
		supportsSpelling:     boolOr(c.SupportsSpelling, false),
		defaultPunctuation:   "none",
		name:                 orDefault(c.Name, defaultEngineName()),
		startMarker:          c.StartMarker,
		crashMarker:          c.CrashMarker,
		hangOnShutdown:       c.HangOnShutdown,
		defaultVoice:         c.DefaultVoice,
		defaultLanguage:      c.DefaultLanguage,
	}

	var err error
	if p.firstChunkDelay, err = parseDur(c.FirstChunkDelay, 500*time.Millisecond); err != nil {
		return nil, fmt.Errorf("stub: first_chunk_delay: %w", err)
	}
	if p.crashAfter, err = parseDur(c.CrashAfter, 50*time.Millisecond); err != nil {
		return nil, fmt.Errorf("stub: crash_after: %w", err)
	}
	if p.durationPerChar, err = parseDur(c.DurationPerChar, 10*time.Millisecond); err != nil {
		return nil, fmt.Errorf("stub: duration_per_char: %w", err)
	}
	if p.minDuration, err = parseDur(c.MinDuration, 60*time.Millisecond); err != nil {
		return nil, fmt.Errorf("stub: min_duration: %w", err)
	}
	if p.shutdownDelay, err = parseDur(c.ShutdownDelay, 0); err != nil {
		return nil, fmt.Errorf("stub: shutdown_delay: %w", err)
	}

	switch strings.ToLower(orDefault(c.Format, "s16le")) {
	case "s16le":
		p.format = enginev1.PCMFormat_PCM_S16LE
	case "f32le":
		p.format = enginev1.PCMFormat_PCM_F32LE
	default:
		return nil, fmt.Errorf("stub: unknown format %q (want s16le|f32le)", c.Format)
	}

	switch strings.ToLower(strings.TrimSpace(c.Punctuation)) {
	case "", "none":
		p.defaultPunctuation = "none"
	case "some":
		p.defaultPunctuation = "some"
	case "most":
		p.defaultPunctuation = "most"
	case "all":
		p.defaultPunctuation = "all"
	default:
		return nil, fmt.Errorf("stub: unknown punctuation %q (want none|some|most|all)", c.Punctuation)
	}

	if p.emitMarks {
		for _, m := range c.Marks {
			parsedMark, perr := parseMark(m)
			if perr != nil {
				return nil, fmt.Errorf("stub: marks: %w", perr)
			}
			p.marks = append(p.marks, parsedMark)
		}
	}
	return p, nil
}

// parseMark parses a "name@offset" entry (e.g. "m1@100ms").
func parseMark(s string) (mark, error) {
	name, off, ok := strings.Cut(s, "@")
	if !ok || name == "" {
		return mark{}, fmt.Errorf("bad mark %q (want name@offset)", s)
	}
	d, err := time.ParseDuration(off)
	if err != nil {
		return mark{}, fmt.Errorf("bad mark offset in %q: %w", s, err)
	}
	return mark{name: name, offset: d}, nil
}

func parseDur(s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	return time.ParseDuration(s)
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

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}
