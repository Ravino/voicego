package lint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/config"
)

func TestPrepareOverlayRoot_StagesCandidatesAndRestoresLogicalPaths(t *testing.T) {
	f := writeRootFixture(t, nil)
	// Candidate root switches defaults.language, and candidates for both the
	// engine config and the included output sink live in the overlay.
	candidateRoot := `[server]
log_level = "warn"
queue_size = 9

[transports.unix]
enabled = true
path = "/tmp/lint-overlay.sock"

[defaults]
engine = "eng"
language = "overlay-lang"
voice = "default"
output_module = "alsa"

[engines]
plugin_dir = "/nonexistent"

[[engines.engine]]
name = "eng"
enabled = true
load = "eager"
config = "` + f.engineCfg + `"

[[include.output]]
path = "` + f.outputPath + `"
`
	overlay := map[string][]byte{
		f.rootPath:   []byte(candidateRoot),
		f.engineCfg:  []byte("name = \"eng\"\nvoice = \"candidate\"\n"),
		f.outputPath: []byte("name = \"alsa\"\nendpoint = \"hw:9\"\n"),
	}
	ov := newOverlayData(overlay)
	staging, err := NewConfigStaging(filepath.Join(f.dir, "rt"))
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Close()
	prepared, err := prepareOverlayRoot(staging, f.rootPath, ov)
	if err != nil {
		t.Fatalf("prepareOverlayRoot: %v", err)
	}
	if prepared.loadPath == f.rootPath {
		t.Fatal("overlay root was not staged")
	}
	stagedRootBytes, err := os.ReadFile(prepared.loadPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stagedRootBytes), "overlay-lang") {
		t.Fatalf("staged root did not use candidate bytes:\n%s", stagedRootBytes)
	}

	loaded, err := config.Load(t.Context(), prepared.loadPath)
	if err != nil {
		t.Fatalf("config.Load staged root: %v", err)
	}
	prepared.restoreLoaded(loaded)
	if loaded.Root.Defaults.Language != "overlay-lang" {
		t.Fatalf("language = %q, want overlay-lang", loaded.Root.Defaults.Language)
	}
	if got := loaded.Root.Engines.Engine[0].Config; got != f.engineCfg {
		t.Fatalf("engine config restored to %q, want %q", got, f.engineCfg)
	}
	if got := loaded.Root.Include.Output[0].Path; got != f.outputPath {
		t.Fatalf("output path restored to %q, want %q", got, f.outputPath)
	}
	if len(loaded.Outputs) != 1 || loaded.Outputs[0].Name != "alsa" {
		t.Fatalf("outputs = %+v, want overlay alsa sink", loaded.Outputs)
	}

	// Staged engine and output candidates exist with candidate bytes and 0600.
	foundVoice, foundSink := false, false
	entries, err := os.ReadDir(staging.Dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("staged %s mode %04o, want 0600", e.Name(), fi.Mode().Perm())
		}
		data, _ := os.ReadFile(filepath.Join(staging.Dir(), e.Name()))
		if strings.Contains(string(data), "candidate") {
			foundVoice = true
		}
		if strings.Contains(string(data), "hw:9") {
			foundSink = true
		}
	}
	if !foundVoice || !foundSink {
		t.Fatalf("staged candidates missing: voice=%v sink=%v", foundVoice, foundSink)
	}

	// Operator files remain untouched.
	diskEngine, _ := os.ReadFile(f.engineCfg)
	if strings.Contains(string(diskEngine), "candidate") {
		t.Fatalf("user engine config modified: %q", diskEngine)
	}
	diskOutput, _ := os.ReadFile(f.outputPath)
	if strings.Contains(string(diskOutput), "hw:9") {
		t.Fatalf("user output config modified: %q", diskOutput)
	}
}

func TestPrepareOverlayRoot_RemapsErrorsToLogicalPath(t *testing.T) {
	f := writeRootFixture(t, nil)
	// Overlay contains an invalid include output candidate. The rewritten root
	// references its staged copy; a parse error must name the logical path.
	ov := newOverlayData(map[string][]byte{
		f.outputPath: []byte("not = [toml\n"),
	})
	staging, err := NewConfigStaging(filepath.Join(f.dir, "rt"))
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Close()
	prepared, err := prepareOverlayRoot(staging, f.rootPath, ov)
	if err != nil {
		t.Fatalf("prepareOverlayRoot: %v", err)
	}
	_, err = config.Load(t.Context(), prepared.loadPath)
	if err == nil {
		t.Fatal("config.Load accepted invalid overlay include")
	}
	remapped := prepared.remapError(err)
	if !strings.Contains(remapped.Error(), f.outputPath) {
		t.Fatalf("remapped error %q does not name logical path %q", remapped.Error(), f.outputPath)
	}
	if strings.Contains(remapped.Error(), "voicego-lint-") {
		t.Fatalf("remapped error still leaks staging path: %v", remapped)
	}
}
