//go:build !rhvoice_real

package main

import "testing"

// TestRHVoiceVoiceTypeFallsBackToLanguageDefault pins the G5 language-default
// tier when a VOICE_TYPE has no matching-gender voice in the requested
// language (and the absence of cross-language candidates).
func TestRHVoiceVoiceTypeFallsBackToLanguageDefault(t *testing.T) {
	cat := newCatalog([]voiceInfo{
		{Name: "Hans", Language: "de", Country: "DE", Gender: "male"},
		{Name: "Irina", Language: "ru", Country: "RU", Gender: "female"},
	}, 24000)
	e := &rhvoiceEngine{catalog: cat}
	if got := e.selectVoiceForType("de", "female1"); got != "Hans" {
		t.Errorf("de female1 unresolved = %q, want language default Hans", got)
	}
	if got := e.selectVoiceForType("ru", "male1"); got != "Irina" {
		t.Errorf("ru male1 unresolved = %q, want language default Irina", got)
	}
	if got := e.selectVoiceForType("zz", "female1"); got != "" {
		t.Errorf("absent language = %q, want empty (plugin default fallback)", got)
	}
}
