package types

import apitypes "voicego/pkg/api/types"

// The canonical language helpers live in the public package pkg/api/types
// (ADR-0007 §2.4). These thin wrappers keep existing internal callers
// unchanged; new engine-plugin code must import voicego/pkg/api/types directly.

// NormalizeLanguageTag returns the canonical BCP-47 form of tag. See
// apitypes.NormalizeLanguageTag.
func NormalizeLanguageTag(tag string) string {
	return apitypes.NormalizeLanguageTag(tag)
}

// MatchLanguage reports whether two BCP-47 tags refer to the same language for
// SSIP matching purposes. See apitypes.MatchLanguage.
func MatchLanguage(a, b string) bool {
	return apitypes.MatchLanguage(a, b)
}

// PrimaryLanguageSubtag returns the normalised primary subtag of tag. See
// apitypes.PrimaryLanguageSubtag.
func PrimaryLanguageSubtag(tag string) string {
	return apitypes.PrimaryLanguageSubtag(tag)
}
