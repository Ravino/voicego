package config

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func TestDigest_FormulaInputsAndExclusions(t *testing.T) {
	base, xdg, _ := w0IsolateEnv(t)
	rootDir := filepath.Join(base, "conf")
	systemDir := filepath.Join(rootDir, "engines.d")
	userDir := filepath.Join(xdg, "voicego", "engines.d")
	w0Mkdir(t, systemDir, 0o755)
	w0Mkdir(t, userDir, 0o700)

	speechPath := filepath.Join(base, "speech.toml")
	outputPath := filepath.Join(base, "output.toml")
	rootCfgPath := filepath.Join(base, "root-engine.toml")
	userCfgPath := filepath.Join(base, "user-engine.toml")
	missingCfgPath := filepath.Join(base, "missing-engine.toml")

	speechText := "name = \"null\"\n"
	outputText := "name = \"null\"\nendpoint = \"null\"\n"
	rootCfgText := "voice = \"en\"\n"
	userCfgText := "voice = \"de\"\n"
	w0Write(t, speechPath, speechText, 0o600)
	w0Write(t, outputPath, outputText, 0o600)
	w0Write(t, rootCfgPath, rootCfgText, 0o600)
	w0Write(t, userCfgPath, userCfgText, 0o600)

	rootPath := filepath.Join(rootDir, "voicego.toml")
	rootText := w0Root("rooteng", `[[include.speech]]
path = `+strconv.Quote(speechPath)+`

[[include.output]]
path = `+strconv.Quote(outputPath)+`

[[engines.engine]]
name = "rooteng"
config = `+strconv.Quote(rootCfgPath)+`

[[engines.engine]]
name = "shadowed"

[[engines.engine]]
name = "missingeng"
config = `+strconv.Quote(missingCfgPath)+`
`)
	w0Write(t, rootPath, rootText, 0o600)

	systemDropInText := w0DropInContent("shadowed", "load = \"lazy\"\n")
	userDropInText := w0DropInContent("extra", "config = "+strconv.Quote(userCfgPath)+"\n")
	systemDropInPath := filepath.Join(systemDir, "shadowed.toml")
	userDropInPath := filepath.Join(userDir, "extra.toml")
	w0Write(t, systemDropInPath, systemDropInText, 0o644)
	w0Write(t, userDropInPath, userDropInText, 0o644)

	loaded, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Independent reference implementation of the §7.1 digest formula.
	hexSum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	inputs := map[string]string{
		normalizeOverlayPath(rootPath):         hexSum(rootText),
		normalizeOverlayPath(outputPath):       hexSum(outputText),
		normalizeOverlayPath(systemDropInPath): hexSum(systemDropInText),
		normalizeOverlayPath(userDropInPath):   hexSum(userDropInText),
		normalizeOverlayPath(rootCfgPath):      hexSum(rootCfgText),
		normalizeOverlayPath(userCfgPath):      hexSum(userCfgText),
		normalizeOverlayPath(missingCfgPath):   "missing",
	}
	paths := make([]string, 0, len(inputs))
	for p := range inputs {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var wire strings.Builder
	wire.WriteString("voicego-config-digest-v1\n")
	for _, p := range paths {
		wire.WriteString(p)
		wire.WriteByte(0)
		wire.WriteString(inputs[p])
		wire.WriteByte('\n')
	}
	wantDigest := "sha256:" + hexSum(wire.String())

	if got := loaded.Digest(); got != wantDigest {
		t.Errorf("Digest() = %s, want %s", got, wantDigest)
	}
	if got := DigestInputs(loaded); got != wantDigest {
		t.Errorf("DigestInputs() = %s, want %s", got, wantDigest)
	}
	if got := DigestInputs(nil); got != "" {
		t.Errorf("DigestInputs(nil) = %q, want empty", got)
	}
	var nilLoaded *Loaded
	if got := nilLoaded.Digest(); got != "" {
		t.Errorf("nil (*Loaded).Digest() = %q, want empty", got)
	}

	// Inputs must be sorted by resolved Path, exclude include.speech, and mark
	// the missing engine config.
	if len(loaded.Inputs) != len(inputs) {
		t.Fatalf("len(Inputs) = %d, want %d: %+v", len(loaded.Inputs), len(inputs), loaded.Inputs)
	}
	for i := 1; i < len(loaded.Inputs); i++ {
		if loaded.Inputs[i-1].Path > loaded.Inputs[i].Path {
			t.Errorf("Inputs not sorted at %d: %q > %q",
				i, loaded.Inputs[i-1].Path, loaded.Inputs[i].Path)
		}
	}
	seen := make(map[string]InputFile, len(loaded.Inputs))
	for _, in := range loaded.Inputs {
		seen[in.Path] = in
	}
	if _, ok := seen[normalizeOverlayPath(speechPath)]; ok {
		t.Error("include.speech path must not be a digest input")
	}
	for p, sum := range inputs {
		in, ok := seen[p]
		if !ok {
			t.Errorf("digest input %q missing", p)
			continue
		}
		if in.SHA256 != sum {
			t.Errorf("input %q SHA256 = %q, want %q", p, in.SHA256, sum)
		}
		if (sum == "missing") != in.Missing {
			t.Errorf("input %q Missing = %v, want %v", p, in.Missing, sum == "missing")
		}
	}
	kinds := map[InputKind]int{}
	for _, in := range loaded.Inputs {
		kinds[in.Kind]++
	}
	wantKinds := map[InputKind]int{
		InputRoot:         1,
		InputOutput:       1,
		InputDropIn:       2,
		InputEngineConfig: 3,
	}
	if !reflect.DeepEqual(kinds, wantKinds) {
		t.Errorf("input kind counts = %v, want %v", kinds, wantKinds)
	}
	if got := string(loaded.EngineConfigBytes["rooteng"]); got != rootCfgText {
		t.Errorf("snapshot rooteng = %q", got)
	}
	if got := string(loaded.EngineConfigBytes["extra"]); got != userCfgText {
		t.Errorf("snapshot drop-in engine config = %q", got)
	}

	// Overlay changes affect the digest without touching disk.
	ovLoaded, err := LoadWithOverlay(t.Context(), rootPath, Overlay{
		systemDropInPath: []byte(w0DropInContent("shadowed", "load = \"eager\"\n")),
	})
	if err != nil {
		t.Fatalf("LoadWithOverlay: %v", err)
	}
	if ovLoaded.Digest() == wantDigest {
		t.Error("digest did not change when a shadowed drop-in changed")
	}
	diskAgain, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("second Load: %v", err)
	}
	if diskAgain.Digest() != wantDigest {
		t.Error("disk digest changed after overlay load")
	}
}

func TestDigest_UnchangedWithoutEnginesDOrEngineConfigs(t *testing.T) {
	base, _, _ := w0IsolateEnv(t)
	rootDir := filepath.Join(base, "conf")
	rootPath := filepath.Join(rootDir, "voicego.toml")
	rootText := w0Root("rooteng", w0DropInContent("rooteng", ""))
	w0Write(t, rootPath, rootText, 0o600)

	a, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("Load a: %v", err)
	}
	b, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("Load b: %v", err)
	}
	if a.Digest() == "" || a.Digest() != b.Digest() {
		t.Errorf("digests differ or empty: a=%q b=%q", a.Digest(), b.Digest())
	}
	if len(a.Inputs) != 1 || a.Inputs[0].Kind != InputRoot {
		t.Errorf("Inputs = %+v, want only root", a.Inputs)
	}
	// Missing candidate directories are still reported so runtime watchers can
	// detect a first-install drop-in.
	if len(a.DropInDirs) != 2 {
		t.Errorf("DropInDirs = %v, want two candidate dirs (user + root sibling)", a.DropInDirs)
	}
	for _, d := range a.DropInDirs {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("candidate dir %q unexpectedly exists or stat failed: %v", d, err)
		}
	}
}
