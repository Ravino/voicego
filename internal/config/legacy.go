// Package-level legacy-name detection for the v2.0.2 espeakng→espeak-ng cut.
//
// The v2.0.2 release renamed the espeak-ng engine identifier from "espeakng"
// (no hyphen, the v2.0.1-and-earlier wire) to "espeak-ng" (with hyphen, the
// speech-dispatcher canonical). There is NO alias map. A voicegod.toml that
// still references "espeakng" under [defaults] or [[engines.engine]] is a
// configuration drift that MUST surface unambiguously at startup — a blind
// owner debugging silent speech stalls through journald cannot distinguish a
// legacy-config drift from a plugin-spawn failure without a copy-pasteable
// migration hint.
//
// Detection runs at the tail of Load (after parse, before Validate) so a
// well-typed-but-legacy-named TOML still produces the FATAL message.
package config

import (
	"errors"
	"strings"
)

// ErrLegacyEspeakngName is the sentinel returned by Load when a voicegod.toml
// references the renamed "espeakng" engine identifier (v2.0.1 and earlier).
// Callers test for it via errors.Is(err, ErrLegacyEspeakngName).
var ErrLegacyEspeakngName = errors.New("config: legacy 'espeakng' engine name (renamed to 'espeak-ng' in v2.0.2)")

// legacyEspeakngMessage is the exact copy-pasteable migration hint written to
// stderr at startup when a legacy name is detected. The format is FROZEN: a
// blind owner reading this through speech-dispatcher (their last-known-good
// speech path) needs the structure to be predictable so the migration steps
// can be recited line-by-line. See CHANGELOG.md v2.0.2 for context.
const legacyEspeakngMessage = `FATAL: engine name 'espeakng' renamed to 'espeak-ng' in voicego v2.0.2.
Update your voicegod.toml:
  [defaults] engine = "espeak-ng"
  [[engines.engine]] name = "espeak-ng"
See CHANGELOG.md for migration details.`

// legacyEspeakngError wraps ErrLegacyEspeakngName so its Error() prints the
// full multi-line copy-pasteable migration hint AND errors.Is still resolves
// to the sentinel.
type legacyEspeakngError struct {
	// sources is the set of TOML field paths that triggered the detection
	// (defaults.engine, engines.engine[i].name, ...). Reported in deterministic
	// order at the end of the message so an operator can correlate the hit
	// against the exact line(s) in their voicegod.toml.
	sources []string
}

// Error renders the FROZEN migration hint followed by the offending field
// paths (one per line, sorted) so the message is fully self-contained.
func (e *legacyEspeakngError) Error() string {
	if e == nil || len(e.sources) == 0 {
		return legacyEspeakngMessage
	}
	var b strings.Builder
	b.WriteString(legacyEspeakngMessage)
	b.WriteString("\nOffending field(s):")
	for _, s := range e.sources {
		b.WriteString("\n  ")
		b.WriteString(s)
	}
	return b.String()
}

// Unwrap returns ErrLegacyEspeakngName so errors.Is(err, ErrLegacyEspeakngName)
// holds for any *legacyEspeakngError.
func (e *legacyEspeakngError) Unwrap() error { return ErrLegacyEspeakngName }

// detectLegacyEspeakngName walks the parsed Root and returns a non-nil error
// IFF any field references the renamed "espeakng" identifier. The check is
// strictly equality against the legacy string — there is NO normalisation
// (case, whitespace), so an operator who typed "ESPEAKNG" or "espeak_ng" (a
// typo) gets the normal "engine not in registry" error path rather than the
// migration-hint path. v2.0.2 is a single sharp cut, not a fuzzy rename.
func detectLegacyEspeakngName(root Root) error {
	const legacy = "espeakng"
	var sources []string
	if root.Defaults.Engine == legacy {
		sources = append(sources, "defaults.engine")
	}
	for i, e := range root.Engines.Engine {
		if e.Name == legacy {
			sources = append(sources, "engines.engine["+itoa(i)+"].name")
		}
	}
	if len(sources) == 0 {
		return nil
	}
	return &legacyEspeakngError{sources: sources}
}
