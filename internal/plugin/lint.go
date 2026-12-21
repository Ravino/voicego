package enginehost

import (
	"fmt"
	"log/slog"

	sdkengine "voicego/pkg/sdk/engine"
)

// LintCatalog validates a cached plugin catalog with the public catalog
// contract validator (pkg/sdk/engine.ValidateCatalog) and maps its issues to
// voicegod's lint policy:
//
//   - a missing GetInfo (info == nil) and plugin default_voice/default_language
//     values absent from the catalog are returned as fatal lint issues;
//   - every other catalog contract violation (language/voice shape, duplicate
//     languages or voices, voice language not declared, variant control
//     characters, gender enum, default_punctuation canonicality, ...) is logged
//     as a WARN and tolerated at runtime.
//
// A nil catalog returns nil; callers handle a missing catalog separately.
func LintCatalog(engineName string, cat *Catalog, logger *slog.Logger) []string {
	if cat == nil {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	var fatal []string
	for _, issue := range sdkengine.ValidateCatalog(cat.Info, cat.Languages, cat.Voices) {
		switch {
		case issue.Field == "info":
			fatal = append(fatal, fmt.Sprintf(
				"engine %q: no GetInfo response cached", engineName))
		case issue.Field == "info.default_voice" && cat.Info != nil:
			fatal = append(fatal, fmt.Sprintf(
				"engine %q: plugin default_voice=%q is not present in the engine's voice catalogue",
				engineName, cat.Info.GetDefaultVoice()))
		case issue.Field == "info.default_language" && cat.Info != nil:
			fatal = append(fatal, fmt.Sprintf(
				"engine %q: plugin default_language=%q is not present in the engine's language catalogue",
				engineName, cat.Info.GetDefaultLanguage()))
		default:
			logger.Warn("voicegod --lint: catalog contract violation",
				slog.String("engine", engineName),
				slog.String("field", issue.Field),
				slog.String("detail", issue.Message))
		}
	}
	return fatal
}
