package enginehost

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

func lintCaptureLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return logger, &buf
}

func validLintCatalog() *Catalog {
	return &Catalog{
		Info: &enginev1.EngineInfo{
			Name:               "lint-engine",
			ProtocolVersion:    enginev1.ProtocolVersion,
			ProtocolMinor:      enginev1.ProtocolMinor,
			DefaultFormat:      enginev1.PCMFormat_PCM_S16LE,
			DefaultVoice:       "voice-en",
			DefaultLanguage:    "en-US",
			DefaultPunctuation: "some",
		},
		Languages: []*enginev1.Language{
			{Code: "en-US", Name: "English"},
		},
		Voices: []*enginev1.Voice{
			{Name: "voice-en", Language: "en-US", Gender: "female"},
		},
	}
}

// TestLintCatalog_Valid verifies the public ValidateCatalog path accepts a
// valid current-contract catalog with no issues or warnings.
func TestLintCatalog_Valid(t *testing.T) {
	logger, buf := lintCaptureLogger()
	issues := LintCatalog("lint-engine", validLintCatalog(), logger)
	if len(issues) != 0 {
		t.Fatalf("LintCatalog(valid) issues = %v, want none", issues)
	}
	if logs := buf.String(); logs != "" {
		t.Fatalf("LintCatalog(valid) logged warnings:\n%s", logs)
	}
}

// TestLintCatalog_ValidateCatalogViolationWarnings verifies the shared public
// validator is invoked and contract violations such as invalid
// default_punctuation are reported as lint warnings.
func TestLintCatalog_ValidateCatalogViolationWarnings(t *testing.T) {
	logger, buf := lintCaptureLogger()
	cat := validLintCatalog()
	cat.Info.DefaultPunctuation = "loud"
	cat.Voices[0].Gender = "robot"

	issues := LintCatalog("lint-engine", cat, logger)
	if len(issues) != 0 {
		t.Fatalf("non-default catalog violations must be warnings, got fatal issues %v", issues)
	}
	logs := buf.String()
	for _, want := range []string{
		"catalog contract violation",
		"engine=lint-engine",
		"field=info.default_punctuation",
		`default_punctuation \"loud\" is invalid`,
		"field=voices[0].gender",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("lint warning %q missing:\n%s", want, logs)
		}
	}
}

// TestLintCatalog_CatalogViolationWarnings verifies the public ValidateCatalog
// rules beyond punctuation/gender are surfaced as lint warnings: invalid engine
// name, empty catalogs, non-canonical languages, duplicate normalized
// languages, voice-name controls, undeclared voice languages, variant controls
// and empty voice languages.
func TestLintCatalog_CatalogViolationWarnings(t *testing.T) {
	logger, buf := lintCaptureLogger()
	cat := &Catalog{
		Info: &enginev1.EngineInfo{
			Name:            "bad name",
			ProtocolVersion: enginev1.ProtocolVersion,
			ProtocolMinor:   enginev1.ProtocolMinor,
			DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		},
		Languages: []*enginev1.Language{
			{Code: "en-US"},
			{Code: "en-us"},
			{Code: "bad/tag"},
		},
		Voices: []*enginev1.Voice{
			{Name: "a", Language: "en-US"},
			{Name: "a", Language: "en-US"},
			{Name: "has space", Language: "fr-FR"},
			{Name: "empty-lang", Language: ""},
			{Name: "ctl-var", Language: "en-US", Variant: "bad\tvariant"},
		},
	}
	issues := LintCatalog("lint-engine", cat, logger)
	if len(issues) != 0 {
		t.Fatalf("catalog violations must be warnings, got fatal issues %v", issues)
	}
	logs := buf.String()
	for _, want := range []string{
		"field=info.name",
		"engine name \\\"bad name\\\" is invalid",
		"field=languages[1].code",
		"not a canonical BCP-47 tag",
		"duplicate language code",
		"field=voices[1].name",
		"duplicate voice name",
		"field=voices[2].name",
		"contains whitespace or control characters",
		"field=voices[2].language",
		"not declared in ListLanguages",
		"field=voices[3].language",
		"has an empty language",
		"field=voices[4].variant",
		"tab/newline/control characters",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("catalog warning %q missing:\n%s", want, logs)
		}
	}
}

// TestLintCatalog_EmptyCatalogsWarn verifies empty language/voice catalogs are
// reported by lint (ADR-0014 §2.4 ValidateCatalog requires at least one of
// each).
func TestLintCatalog_EmptyCatalogsWarn(t *testing.T) {
	logger, buf := lintCaptureLogger()
	cat := &Catalog{
		Info: &enginev1.EngineInfo{
			Name:            "lint-engine",
			ProtocolVersion: enginev1.ProtocolVersion,
			ProtocolMinor:   enginev1.ProtocolMinor,
			DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		},
	}
	issues := LintCatalog("lint-engine", cat, logger)
	if len(issues) != 0 {
		t.Fatalf("empty catalogs must be warnings, got fatal issues %v", issues)
	}
	logs := buf.String()
	for _, want := range []string{
		"field=languages",
		"at least one language is required",
		"field=voices",
		"at least one voice is required",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("empty-catalog warning %q missing:\n%s", want, logs)
		}
	}
}

// TestLintCatalog_FatalDefaultMembership verifies plugin defaults absent from
// the catalog remain fatal lint issues consistent with existing lint policy.
func TestLintCatalog_FatalDefaultMembership(t *testing.T) {
	logger, buf := lintCaptureLogger()
	cat := validLintCatalog()
	cat.Info.DefaultVoice = "missing-voice"
	cat.Info.DefaultLanguage = "fr-FR"

	issues := LintCatalog("lint-engine", cat, logger)
	if len(issues) != 2 {
		t.Fatalf("fatal issues = %v, want 2 default membership issues", issues)
	}
	joined := strings.Join(issues, "\n")
	for _, want := range []string{
		`plugin default_voice="missing-voice" is not present in the engine's voice catalogue`,
		`plugin default_language="fr-FR" is not present in the engine's language catalogue`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("fatal issue %q missing from %v", want, issues)
		}
	}
	if logs := buf.String(); logs != "" {
		t.Fatalf("fatal default membership issues must not also warn:\n%s", logs)
	}
}

// TestLintCatalog_NilCatalog verifies the helper is nil-safe.
func TestLintCatalog_NilCatalog(t *testing.T) {
	logger, buf := lintCaptureLogger()
	if issues := LintCatalog("nil-engine", nil, logger); len(issues) != 0 {
		t.Fatalf("LintCatalog(nil) = %v, want none", issues)
	}
	if logs := buf.String(); logs != "" {
		t.Fatalf("LintCatalog(nil) logged warnings:\n%s", logs)
	}
}
