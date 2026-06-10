package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the piper plugin's OWN config schema (SPEC_V2 §4.6, §5.2 — the
// plugin owns its config entirely; voicegod never parses this). It is read from
// the path in VOICEGO_PLUGIN_CONFIG as TOML. Every field is optional with a
// documented default so an empty/absent file yields a working engine PROVIDED
// models_path exists with at least one bundle.
type Config struct {
	// ModelsPath is the directory the plugin scans for Piper-VITS voice bundles
	// at init. Each bundle is a SUBDIR containing <voice>.onnx + tokens.txt +
	// espeak-ng-data/. Empty / absent => the plugin tries a small list of
	// defaults (see modelsPathCandidates); if none exist init fails — there is
	// no compiled-in default voice. The owner's research models live at
	// /tmp/sherpapiper.
	ModelsPath string `toml:"models_path"`

	// DefaultVoice is the voice name (the .onnx stem, e.g.
	// "en_US-amy-low") loaded when a SynthRequest carries no voice. Empty
	// leaves piper to pick the alphabetically-first catalogue entry as the
	// default. A non-empty value MUST be in the catalogue or init fails (the
	// handshake fails, the host marks the engine EXCLUDED — actionable rather
	// than failing the first SPEAK).
	DefaultVoice string `toml:"default_voice"`

	// DefaultLanguage is advertised as the fallback wire language when a
	// request omits both voice and language. Empty leaves it unset.
	DefaultLanguage string `toml:"default_language"`

	// NumThreads is OfflineTtsModelConfig.NumThreads — the onnxruntime intra-op
	// thread count for VITS inference. <=0 selects the documented default (8).
	// 8 is the round-2 default for hybrid CPUs (the owner's i7-1355U is 4P+8E
	// — empirical first-chunk ~56 ms at NT=8 vs ~74 ms at NT=4). Override
	// downward if other CGo plugins on the host need cores; values above the
	// physical core count typically plateau or regress (research data).
	NumThreads int `toml:"num_threads"`

	// MaxNumSentences is OfflineTtsConfig.MaxNumSentences — the per-callback
	// sentence batch size. <=0 selects the documented default (1) so each
	// callback delivers exactly one sentence's PCM (the per-sentence streaming
	// surface). Values >1 batch sentences before the callback fires, delaying
	// first-chunk for multi-sentence text.
	MaxNumSentences int `toml:"max_num_sentences"`

	// VoiceLRUCap is the maximum number of loaded OfflineTts handles the engine
	// keeps resident. <=0 selects the documented default (4 — covers the
	// typical screen-reader rotation of one or two language voices plus
	// occasional variants without paying the ~1 s onnxruntime model load on
	// every lang switch). Each loaded VITS handle costs ~50 MiB resident on
	// the owner's i7-1355U; a cap of 4 ≈ 200 MiB worst-case, acceptable for
	// the latency win on lang_switch storms (4.14 lang-switch BEGIN budget).
	VoiceLRUCap int `toml:"voice_lru_cap"`

	// Provider is OfflineTtsModelConfig.Provider — the onnxruntime execution
	// provider name ("cpu", "cuda", "coreml", ...). Empty selects the documented
	// default ("cpu"). The Debian 13 host targets CPU.
	Provider string `toml:"provider"`

	// PreloadVoices is the list of voice bundle names (the .onnx stems —
	// "en_US-amy-low", "ru_RU-denis-medium", …) the plugin loads into the LRU
	// at init() BEFORE handshake completes. Each preload pays the ~1.6 s
	// onnxruntime cold-load cost once at process start; the first SPEAK against
	// every preloaded voice is then warm (no cold-load latency, no client
	// timeout, no silent SPEAK on language switch). Unknown names are logged at
	// WARN and skipped — they do NOT fail init. Empty list disables the
	// behaviour and falls back to lazy-on-first-SPEAK; nil (no key in TOML)
	// preloads the first preloadDefaultCount catalogue voices (covers the
	// common single-language and bilingual screen-reader rotations without
	// operator config).
	//
	// Costs ~50 MiB resident per preloaded handle on the owner's i7-1355U;
	// keep the list ≤ VoiceLRUCap or later loads will evict earlier ones.
	PreloadVoices []string `toml:"preload_voices"`
}

// modelsPathCandidates is the ordered list of models_path locations probed when
// the operator did not set an explicit ModelsPath. The owner's runtime layout
// uses ~/.local/share/voicego/models (XDG data dir) — probed first via
// userModelsPath so an unconfigured production install picks it up. The
// /tmp/sherpapiper entry remains for the legacy research location the real-
// backend tests still target. The system-wide paths cover ops deployments.
//
// modelsPathCandidates is computed lazily because os.UserHomeDir can fail in
// pathological environments (chroot, missing $HOME); a failure there is silent
// — the candidate is just skipped.
var modelsPathCandidates = buildModelsPathCandidates()

func buildModelsPathCandidates() []string {
	out := make([]string, 0, 4)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		out = append(out, home+"/.local/share/voicego/models")
	}
	out = append(out,
		"/tmp/sherpapiper",
		"/usr/share/voicego/piper-models",
		"/usr/local/share/voicego/piper-models",
	)
	return out
}

// parsedConfig is the validated, type-converted config the engine consumes.
type parsedConfig struct {
	modelsPath      string
	defaultVoice    string
	defaultLanguage string
	numThreads      int
	maxNumSentences int
	voiceLRUCap     int
	provider        string

	// preloadVoices is the operator-configured preload list. nil means
	// "preload the first preloadDefaultCount catalogue voices"; an empty
	// (non-nil) slice means "no preload — strictly lazy". The engine treats
	// the two cases distinctly; loadConfig records absence-in-TOML as nil.
	preloadVoices []string
	// preloadDefault is true when preloadVoices was unset in TOML — the
	// engine picks defaults from the catalogue at init().
	preloadDefault bool
}

// Documented defaults (also reported by doc.go and piper.example.toml).
const (
	// defaultNumThreads was bumped 4 → 8 in round-2 latency work. On the
	// owner's i7-1355U (hybrid 4P+8E layout) NT=8 measured first-chunk ~56 ms
	// vs ~74 ms at NT=4 — the onnxruntime intra-op pool benefits from filling
	// every core that can do useful work, and oversubscription at NT=8 only
	// marginally costs sink RT-thread headroom in practice. Operators with
	// other heavy CGo plugins on the same box should override downward.
	defaultNumThreads      = 8
	defaultMaxNumSentences = 1
	// defaultVoiceLRUCap was bumped from 1 → 4 in the C2 latency work: the
	// owner's screen-reader rotation alternates en-US ↔ ru-RU plus an
	// occasional variant, so cap=1 paid a ~1 s onnxruntime load on every
	// language flip. Cap=4 keeps the working set resident at the cost of
	// ~200 MiB worst-case (50 MiB per loaded handle on the i7-1355U).
	defaultVoiceLRUCap = 4
	defaultProvider    = "cpu"
	// preloadDefaultCount is the number of catalogue voices the plugin warms
	// at init() when the operator did not set preload_voices in TOML. 2 covers
	// the owner's typical bilingual rotation (one English + one Russian voice)
	// without exceeding the default voice_lru_cap of 4 — leaving headroom for
	// occasional variants. Pre-warmed voices pay ~1.6 s onnxruntime load cost
	// ONCE at process start; the first SPEAK is then warm (no client timeout,
	// no silent first SPEAK on language switch).
	preloadDefaultCount = 2
	// coldLoadGrace is the wall-clock budget for finishing a SPEAK that hit
	// the LRU cold-load path. While this budget is in effect the synth
	// IGNORES request-context cancellation — Orca / the SDK frequently
	// cancels a SPEAK that took >1 s, and aborting at that point silences
	// the entire utterance. We let the user hear what they asked for, with a
	// hard ceiling of coldLoadGrace + the load time itself so the engine
	// never deadlocks on a runaway cold path.
	coldLoadGrace = 3 * time.Second
)

// loadConfig reads + parses the plugin config from path (the
// VOICEGO_PLUGIN_CONFIG value). An empty path yields all defaults so the plugin
// is runnable with no config provided one of the modelsPathCandidates exists. A
// present-but-broken file is an init error that must prevent the handshake
// (main exits before Serve).
func loadConfig(path string) (*parsedConfig, error) {
	c := Config{}
	if path != "" {
		if _, err := toml.DecodeFile(path, &c); err != nil {
			return nil, fmt.Errorf("%w: parsing %q: %w", ErrConfig, path, err)
		}
	}
	return c.normalize()
}

func (c Config) normalize() (*parsedConfig, error) {
	p := &parsedConfig{
		modelsPath:      strings.TrimSpace(c.ModelsPath),
		defaultVoice:    strings.TrimSpace(c.DefaultVoice),
		defaultLanguage: strings.TrimSpace(c.DefaultLanguage),
		numThreads:      c.NumThreads,
		maxNumSentences: c.MaxNumSentences,
		voiceLRUCap:     c.VoiceLRUCap,
		provider:        strings.TrimSpace(c.Provider),
	}
	if p.numThreads <= 0 {
		p.numThreads = defaultNumThreads
	}
	if p.maxNumSentences <= 0 {
		p.maxNumSentences = defaultMaxNumSentences
	}
	if p.voiceLRUCap <= 0 {
		p.voiceLRUCap = defaultVoiceLRUCap
	}
	if p.provider == "" {
		p.provider = defaultProvider
	}
	// Preload list: nil from TOML = "pick catalogue defaults at init"; empty
	// non-nil slice = "explicit no preload". Trim every name; drop empties so
	// `preload_voices = [""]` is equivalent to `preload_voices = []`.
	if c.PreloadVoices == nil {
		p.preloadDefault = true
		p.preloadVoices = nil
	} else {
		p.preloadDefault = false
		p.preloadVoices = make([]string, 0, len(c.PreloadVoices))
		for _, v := range c.PreloadVoices {
			v = strings.TrimSpace(v)
			if v != "" {
				p.preloadVoices = append(p.preloadVoices, v)
			}
		}
	}
	return p, nil
}
