package server

import (
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"voicego/internal/ssip"
	enginev1 "voicego/pkg/api/engine/v1"
)

func writeRawTolerant(t *testing.T, w io.Writer, s string) {
	t.Helper()
	// The server may close the connection mid-write on an over-cap body; a
	// broken-pipe error is expected and ignored.
	_, _ = io.WriteString(w, s)
}

func TestSession_SpeakDataLimit_ExactBoundaryMultiLine(t *testing.T) {
	defaults := defaultSettings()
	defaults.MaxDataBytes = 64
	f := newSessionFixture(t, defaults)
	if f.sess.maxDataBytes != 64 {
		t.Fatalf("session maxDataBytes = %d, want 64", f.sess.maxDataBytes)
	}
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// 20 + 1 + 21 + 1 + 21 = 64 decoded bytes across three lines.
	lines := []string{
		strings.Repeat("a", 20),
		strings.Repeat("b", 21),
		strings.Repeat("c", 21),
	}
	payload := "SPEAK\r\n" + strings.Join(lines, "\r\n") + "\r\n.\r\n"
	if _, err := io.WriteString(f.client, payload); err != nil {
		t.Fatalf("write exact-boundary SPEAK: %v", err)
	}
	if fr := nextFrame(t, frames); fr.code != ssip.CodeOKReceivingData {
		t.Fatalf("frame = %d, want 230", fr.code)
	}
	if fr := nextFrame(t, frames); fr.code != ssip.CodeOKMessageQueued {
		t.Fatalf("frame = %d, want 225", fr.code)
	}
	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != ssip.CodeOKBye {
		t.Fatalf("QUIT reply = %d, want 231", fr.code)
	}
	waitClosed(t, done, time.Second)
}

func TestSession_SpeakDataLimit_MultiLineOversizedCloses(t *testing.T) {
	defaults := defaultSettings()
	defaults.MaxDataBytes = 64
	f := newSessionFixture(t, defaults)
	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// One byte over the total cap: 20 + 1 + 21 + 1 + 22 = 65.
	lines := []string{
		strings.Repeat("a", 20),
		strings.Repeat("b", 21),
		strings.Repeat("c", 22),
	}
	payload := "SPEAK\r\n" + strings.Join(lines, "\r\n") + "\r\n.\r\n"
	writeRawTolerant(t, f.client, payload)

	if fr := nextFrame(t, frames); fr.code != ssip.CodeOKReceivingData {
		t.Fatalf("frame = %d, want 230", fr.code)
	}
	select {
	case fr, ok := <-frames:
		if ok {
			t.Fatalf("oversized multi-line SPEAK produced frame %d %v; want close with no 225", fr.code, fr.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("connection did not close after oversized multi-line SPEAK")
	}
	waitClosed(t, done, 2*time.Second)
}

func assertLineSafe(t *testing.T, label, line string, allowTab bool) {
	t.Helper()
	if !utf8.ValidString(line) {
		t.Errorf("%s: invalid UTF-8 %q", label, line)
	}
	for _, r := range line {
		if r == 0x7f || (r < 0x20 && !(allowTab && r == '\t')) {
			t.Errorf("%s: control rune %U in %q", label, r, line)
		}
	}
	if got := utf8.RuneCountInString(line); got > 3*maxMetadataRunes+64 {
		t.Errorf("%s: line is %d runes, want bounded metadata (<= %d)", label, got, 3*maxMetadataRunes+64)
	}
}

func TestSession_CatalogMetadataSanitized(t *testing.T) {
	evilEngine := "Alice\r\n250 OK\x00\x1b" + strings.Repeat("E", 400)
	evilVoice := "Bob\r\n250 OK\x00\x01\t" + strings.Repeat("V", 400)
	evilLangCode := "en-US\r\n250 OK\x00"
	evilLangName := "Lang\r\nInjected\x1b" + strings.Repeat("L", 400)
	evilVariant := "low\r\n250 OK\x00"
	evilGender := "male\r\n250 OK\x00"

	defaults := defaultSettings()
	defaults.Engine = evilEngine
	f := newSessionFixture(t, defaults)
	cat := EngineCatalogSnapshot{
		Languages: []*enginev1.Language{
			{Code: "en-US", Name: evilLangName},
			{Code: evilLangCode, Name: "EvilCodeName"},
		},
		Voices: []*enginev1.Voice{
			{Name: evilVoice, Language: "en-US", Variant: evilVariant, Gender: evilGender},
			{Name: "normal", Language: "en-US", Variant: "", Gender: ""},
		},
	}
	f.dir.names = []string{evilEngine, "fake"}
	f.dir.cats[evilEngine] = cat
	f.dir.cats["fake"] = cat

	done := f.startSessionLoop()
	frames := f.readFrames(t.Context())

	// LIST SYNTHESIS_VOICES: tab-separated fields stay parseable, no injection.
	f.sendLine("LIST SYNTHESIS_VOICES")
	fr := nextFrame(t, frames)
	if fr.code != ssip.CodeOKVoiceListSent || len(fr.body) != 3 {
		t.Fatalf("LIST SYNTHESIS_VOICES code=%d body=%v, want 249 with 2 lines + term", fr.code, fr.body)
	}
	for i, line := range fr.body[:2] {
		assertLineSafe(t, "LIST SYNTHESIS_VOICES", line, true)
		if got := strings.Count(line, "\t"); got != 2 {
			t.Errorf("LIST SYNTHESIS_VOICES line %d has %d tabs, want 2: %q", i, got, line)
		}
	}
	if !strings.HasPrefix(fr.body[0], "Bob  250 OK") {
		t.Errorf("sanitized voice line = %q, want Bob  250 OK prefix", fr.body[0])
	}
	if fr.body[1] != "normal\ten-US\tnone" {
		t.Errorf("normal voice line = %q, want normal\\ten-US\\tnone", fr.body[1])
	}

	// X-VOICES: name + gender sanitized.
	f.sendLine("X-VOICES")
	fr = nextFrame(t, frames)
	if fr.code != ssip.CodeOKVoiceList || len(fr.body) != 3 {
		t.Fatalf("X-VOICES code=%d body=%v, want 284 with 2 lines + term", fr.code, fr.body)
	}
	for _, line := range fr.body[:2] {
		assertLineSafe(t, "X-VOICES", line, false)
	}
	if !strings.HasPrefix(fr.body[0], "Bob  250 OK") || !strings.HasSuffix(fr.body[0], " lazy") {
		t.Errorf("X-VOICES evil line = %q, want Bob  250 OK prefix and lazy suffix", fr.body[0])
	}
	if fr.body[1] != "normal unknown lazy" {
		t.Errorf("X-VOICES normal line = %q", fr.body[1])
	}

	// X-LANGUAGES and LIST LANGUAGES: code + human name sanitized.
	for _, tc := range []struct {
		cmd  string
		code int
	}{{"X-LANGUAGES", ssip.CodeOKLanguageList}, {"LIST LANGUAGES", ssip.CodeOKLanguageListSent}} {
		f.sendLine(tc.cmd)
		fr = nextFrame(t, frames)
		if fr.code != tc.code || len(fr.body) != 3 {
			t.Fatalf("%s code=%d body=%v, want %d with 2 lines + term", tc.cmd, fr.code, fr.body, tc.code)
		}
		for _, line := range fr.body[:2] {
			assertLineSafe(t, tc.cmd, line, false)
			if strings.Contains(line, "\r") || strings.Contains(line, "\n") {
				t.Errorf("%s line injection: %q", tc.cmd, line)
			}
		}
		if !strings.HasPrefix(fr.body[0], "en-US Lang  Injected ") {
			t.Errorf("%s first line = %q, want sanitized name prefix", tc.cmd, fr.body[0])
		}
	}

	// X-ENGINES, LIST OUTPUT_MODULES, X-CAPABILITIES: engine name sanitized.
	for _, tc := range []struct {
		cmd  string
		code int
	}{
		{"X-ENGINES", ssip.CodeOKEngineList},
		{"LIST OUTPUT_MODULES", ssip.CodeOKModulesListSent},
	} {
		f.sendLine(tc.cmd)
		fr = nextFrame(t, frames)
		if fr.code != tc.code || len(fr.body) != 3 {
			t.Fatalf("%s code=%d body=%v, want %d with 2 lines + term", tc.cmd, fr.code, fr.body, tc.code)
		}
		for _, line := range fr.body[:2] {
			assertLineSafe(t, tc.cmd, line, false)
		}
		if !strings.HasPrefix(fr.body[0], "Alice  250 OK") {
			t.Errorf("%s first engine line = %q, want sanitized Alice prefix", tc.cmd, fr.body[0])
		}
	}

	f.sendLine("X-CAPABILITIES")
	fr = nextFrame(t, frames)
	if fr.code != ssip.CodeOKCapabilities {
		t.Fatalf("X-CAPABILITIES code=%d", fr.code)
	}
	foundEngine := false
	for _, line := range fr.body {
		assertLineSafe(t, "X-CAPABILITIES", line, false)
		if strings.HasPrefix(line, "engine: ") {
			foundEngine = true
			if strings.HasPrefix(line, "engine: Alice") && !strings.HasPrefix(line, "engine: Alice  250 OK") {
				t.Errorf("X-CAPABILITIES engine line = %q, want sanitized Alice", line)
			}
		}
	}
	if !foundEngine {
		t.Error("X-CAPABILITIES missing engine lines")
	}

	// GET OUTPUT_MODULE returns the sanitized effective engine name.
	f.sendLine("GET OUTPUT_MODULE")
	fr = nextFrame(t, frames)
	if fr.code != ssip.CodeOKGet || len(fr.body) != 2 {
		t.Fatalf("GET OUTPUT_MODULE code=%d body=%v", fr.code, fr.body)
	}
	assertLineSafe(t, "GET OUTPUT_MODULE", fr.body[0], false)
	if !strings.HasPrefix(fr.body[0], "Alice  250 OK") {
		t.Errorf("GET OUTPUT_MODULE = %q, want sanitized Alice", fr.body[0])
	}

	// knownEnginesHint in an unknown-engine 4xx is sanitized.
	f.sendLine("X-LANGUAGES nosuch")
	fr = nextFrame(t, frames)
	if fr.code != ssip.CodeCanonicalParamInvalid {
		t.Fatalf("X-LANGUAGES nosuch code=%d want 514", fr.code)
	}
	hint := strings.Join(fr.body, " ")
	assertLineSafe(t, "knownEnginesHint", hint, false)
	if !strings.Contains(hint, "Alice  250 OK") {
		t.Errorf("knownEnginesHint = %q, want sanitized engine name", hint)
	}

	f.sendLine("QUIT")
	if fr := nextFrame(t, frames); fr.code != ssip.CodeOKBye {
		t.Fatalf("QUIT reply=%d", fr.code)
	}
	waitClosed(t, done, time.Second)
}
