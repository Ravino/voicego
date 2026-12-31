package main

import (
	"context"
	"os"
	"path/filepath"
	"sort"

	enginesdk "voicego/pkg/sdk/engine"
)

// catalogEntry is one voice reported by the backend. ID is the canonical wire
// voice identifier; Aliases are additional ids/display names accepted by the
// native engine for preset selection. Path is the pack directory opened by the
// engine for synthesis.
type catalogEntry struct {
	ID         string
	Name       string
	Language   string
	SampleRate uint32
	Version    string
	Path       string
	Aliases    []string
	Default    bool
	Preset     string
	Timbre     int32
	SpeedVal   int32
}

// synthRequest is the native-units synthesis payload handed to the backend.
// All parameter conversion from the SSIP wire scale happens in the engine
// layer before this struct is built.
type synthRequest struct {
	VoiceID   string
	VoicePath string
	VoiceRate uint32
	Text      string
	// Native engine controls after wire/config mapping.
	Speed  int32
	Pitch  int32
	Volume int32
	Rate   float64
	Timbre int32
	Engine string
	DictOn bool
	Lang   string
	// Optional dictionary file or directory passed as params.dict_path.
	DictPath string
	// ChunkSamples is the PCM callback chunk size (engine clamps [64, 65536]).
	ChunkSamples uint32
}

// backend isolates the synthesis core (linked Rust staticlib under tremola_real,
// deterministic pure-Go stub otherwise) from the plugin contract handled in
// engine.go.
type backend interface {
	// libraryVersion is reported verbatim as EngineInfo.library_version.
	libraryVersion() string
	// reentrant reports whether concurrent synthesize calls are safe.
	reentrant() bool
	// listVoices discovers installed voice packs under voicesDir. It returns
	// an error when the C ABI call fails; a missing directory yields an empty
	// slice and nil error.
	listVoices(voicesDir string) ([]catalogEntry, error)
	// synthesize streams mono S16LE PCM at req.VoiceRate into sink, honouring
	// ctx cancellation promptly.
	synthesize(ctx context.Context, req synthRequest, sink enginesdk.Sink) error
	// shutdown releases backend resources once, after all synthesize calls
	// have returned.
	shutdown(ctx context.Context) error
}

// hasTremolaPack reports whether dir carries a Tremola pack.json descriptor.
func hasTremolaPack(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, "pack.json"))
	return err == nil && !info.IsDir()
}

// tremolaPackDirs returns the candidate pack directories under root. A pack
// directory is identified by pack.json. Root itself, <root>/full and
// <root>/tremola are preferred, then immediate child directories, so both the
// catalog-restored <data_path>/full layout and flat pack roots work.
func tremolaPackDirs(root string) []string {
	if root == "" {
		return nil
	}
	var dirs []string
	seen := make(map[string]bool)
	add := func(dir string) {
		if dir == "" || seen[dir] {
			return
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	if hasTremolaPack(root) {
		add(root)
	}
	for _, sub := range []string{"full", "tremola"} {
		dir := filepath.Join(root, sub)
		if hasTremolaPack(dir) {
			add(dir)
		}
	}
	if entries, err := os.ReadDir(root); err == nil {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			if entry.IsDir() {
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			dir := filepath.Join(root, name)
			if hasTremolaPack(dir) {
				add(dir)
			}
		}
	}
	return dirs
}
