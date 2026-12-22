package config

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestDropIn_PrecedenceProvenanceAndShadowing(t *testing.T) {
	base, xdg, _ := w0IsolateEnv(t)
	rootDir := filepath.Join(base, "root")
	systemDir := filepath.Join(rootDir, "engines.d")
	userDir := filepath.Join(xdg, "voicego", "engines.d")
	cfgPath := filepath.Join(base, "plugin-cfg.toml")
	t.Setenv("W0_PLUGIN_CFG", cfgPath)
	w0Write(t, cfgPath, "voice = \"en\"\n", 0o600)

	rootPath := filepath.Join(rootDir, "voicego.toml")
	rootText := w0Root("rooteng", `[[engines.engine]]
name = "rooteng"

[[engines.engine]]
name = "root-shadow"
`)
	w0Write(t, rootPath, rootText, 0o600)

	w0Mkdir(t, systemDir, 0o755)
	w0Write(t, filepath.Join(systemDir, "shared.toml"),
		w0DropInContent("shared", "load = \"lazy\"\n"), 0o644)
	w0Write(t, filepath.Join(systemDir, "override.toml"),
		w0DropInContent("override", "validate = \"strict\"\n"), 0o644)
	w0Write(t, filepath.Join(systemDir, "sysonly.toml"),
		w0DropInContent("sysonly", "enabled = false\nload = \"lazy\"\n"), 0o644)
	w0Write(t, filepath.Join(systemDir, "root-shadow.toml"),
		w0DropInContent("root-shadow", ""), 0o644)

	w0Mkdir(t, userDir, 0o700)
	w0Write(t, filepath.Join(userDir, "override.toml"),
		w0DropInContent("override", "config = \"$W0_PLUGIN_CFG\"\nload = \"lazy\"\n"), 0o644)
	w0Write(t, filepath.Join(userDir, "shared.toml"),
		w0DropInContent("shared", "validate = \"strict\"\n"), 0o644)
	// Non-TOML entries are ignored.
	w0Write(t, filepath.Join(systemDir, "README.txt"), "not a config\n", 0o644)
	w0Write(t, filepath.Join(systemDir, "ignored.toml.bak"), "not a config\n", 0o644)

	loaded, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	wantOrder := []string{"rooteng", "root-shadow", "sysonly", "override", "shared"}
	var gotOrder []string
	for _, e := range loaded.Root.Engines.Engine {
		gotOrder = append(gotOrder, e.Name)
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("merged engine order = %v, want %v", gotOrder, wantOrder)
	}

	resolvedRoot := normalizeOverlayPath(rootPath)
	resolvedSystem := func(name string) string {
		return normalizeOverlayPath(filepath.Join(systemDir, name))
	}
	resolvedUser := func(name string) string {
		return normalizeOverlayPath(filepath.Join(userDir, name))
	}
	byName := make(map[string]EngineV2Spec, len(loaded.Root.Engines.Engine))
	for _, e := range loaded.Root.Engines.Engine {
		byName[e.Name] = e
	}

	for _, rootName := range []string{"rooteng", "root-shadow"} {
		e := byName[rootName]
		if e.DropIn || e.DropInPath != "" || e.SourcePath != resolvedRoot {
			t.Errorf("%s provenance = SourcePath=%q DropIn=%v DropInPath=%q, want root %q",
				rootName, e.SourcePath, e.DropIn, e.DropInPath, resolvedRoot)
		}
		if !e.Enabled {
			t.Errorf("root %s: Enabled = false, want default true", rootName)
		}
	}
	if e := byName["root-shadow"]; e.EnabledSet {
		t.Error("root-shadow: EnabledSet = true, want false (omitted)")
	}

	sys := byName["sysonly"]
	if !sys.DropIn || sys.DropInPath != resolvedSystem("sysonly.toml") ||
		sys.SourcePath != resolvedSystem("sysonly.toml") {
		t.Errorf("sysonly provenance = %+v", sys)
	}
	if sys.Enabled || !sys.EnabledSet {
		t.Errorf("sysonly Enabled=%v EnabledSet=%v, want false/true", sys.Enabled, sys.EnabledSet)
	}
	if sys.Load != LoadLazyToken {
		t.Errorf("sysonly Load = %q, want lazy", sys.Load)
	}

	over := byName["override"]
	if !over.DropIn || over.DropInPath != resolvedUser("override.toml") {
		t.Errorf("override provenance = %+v", over)
	}
	if over.Config != cfgPath {
		t.Errorf("override Config = %q, want env-expanded %q", over.Config, cfgPath)
	}
	// A user drop-in replaces the whole stanza; system validate=strict does not
	// leak into the winning entry.
	if over.Load != LoadLazyToken || over.Validate != "" {
		t.Errorf("override load=%q validate=%q, want lazy/empty", over.Load, over.Validate)
	}
	if !over.Enabled || over.EnabledSet {
		t.Errorf("override Enabled=%v EnabledSet=%v, want true/false", over.Enabled, over.EnabledSet)
	}
	if sh := byName["shared"]; sh.Validate != EngineValidateStrict || sh.Load != "" {
		t.Errorf("shared stanza = %+v, want user winner validate=strict load=\"\"", sh)
	}

	wantShadowed := []ShadowedDropIn{
		{
			Name:         "override",
			ShadowedPath: resolvedSystem("override.toml"),
			WinnerPath:   resolvedUser("override.toml"),
			WinnerSource: ShadowSourceDropIn,
		},
		{
			Name:         "root-shadow",
			ShadowedPath: resolvedSystem("root-shadow.toml"),
			WinnerPath:   resolvedRoot,
			WinnerSource: ShadowSourceRoot,
		},
		{
			Name:         "shared",
			ShadowedPath: resolvedSystem("shared.toml"),
			WinnerPath:   resolvedUser("shared.toml"),
			WinnerSource: ShadowSourceDropIn,
		},
	}
	if !reflect.DeepEqual(loaded.ShadowedDropIns, wantShadowed) {
		t.Errorf("ShadowedDropIns =\n %+v\nwant\n %+v", loaded.ShadowedDropIns, wantShadowed)
	}
	for _, s := range loaded.ShadowedDropIns {
		if !strings.Contains(s.String(), s.Name) || !strings.Contains(s.String(), s.ShadowedPath) {
			t.Errorf("ShadowedDropIn.String() = %q", s.String())
		}
	}

	wantDirs := []string{filepath.Clean(userDir), filepath.Clean(systemDir)}
	if !reflect.DeepEqual(loaded.DropInDirs, wantDirs) {
		t.Errorf("DropInDirs = %v, want %v", loaded.DropInDirs, wantDirs)
	}
	if got := ResolveDropInDirs(rootPath); !reflect.DeepEqual(got, wantDirs) {
		t.Errorf("ResolveDropInDirs = %v, want %v", got, wantDirs)
	}

	dropinInputs := 0
	paths := make([]string, 0)
	for _, in := range loaded.Inputs {
		if in.Kind == InputDropIn {
			dropinInputs++
			paths = append(paths, in.Path)
		}
	}
	if dropinInputs != 6 {
		t.Errorf("drop-in digest inputs = %d, want 6 (all files incl. shadowed)", dropinInputs)
	}
	if len(loaded.Inputs) != 8 {
		t.Errorf("total digest inputs = %d, want 8 (root + 6 drop-ins + engine config)", len(loaded.Inputs))
	}
	sortedPaths := append([]string(nil), paths...)
	sort.Strings(sortedPaths)
	if !reflect.DeepEqual(paths, sortedPaths) {
		t.Errorf("drop-in inputs not sorted: %v", paths)
	}
}

func TestDropIn_SameDirAsUserDeduplicated(t *testing.T) {
	_, xdg, _ := w0IsolateEnv(t)
	rootDir := filepath.Join(xdg, "voicego")
	rootPath := filepath.Join(rootDir, "voicego.toml")
	dropDir := filepath.Join(rootDir, "engines.d")
	w0Write(t, rootPath, w0Root("eng", ""), 0o600)
	w0Mkdir(t, dropDir, 0o700)
	w0Write(t, filepath.Join(dropDir, "eng.toml"), w0DropInContent("eng", ""), 0o644)

	loaded, err := Load(t.Context(), rootPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.Root.Engines.Engine) != 1 || loaded.Root.Engines.Engine[0].Name != "eng" {
		t.Fatalf("engines = %+v, want one eng", loaded.Root.Engines.Engine)
	}
	if len(loaded.ShadowedDropIns) != 0 {
		t.Errorf("ShadowedDropIns = %+v, want none", loaded.ShadowedDropIns)
	}
	if len(loaded.DropInDirs) != 1 || loaded.DropInDirs[0] != filepath.Clean(dropDir) {
		t.Errorf("DropInDirs = %v, want single %q", loaded.DropInDirs, filepath.Clean(dropDir))
	}
	dirs := ResolveDropInDirs(rootPath)
	if len(dirs) != 1 || dirs[0] != filepath.Clean(dropDir) {
		t.Errorf("ResolveDropInDirs = %v, want single %q", dirs, filepath.Clean(dropDir))
	}
}

func TestDropIn_OverlayOnlyAndOverlayOverride(t *testing.T) {
	base, xdg, _ := w0IsolateEnv(t)
	rootDir := filepath.Join(base, "conf")
	rootPath := filepath.Join(rootDir, "voicego.toml")
	w0Write(t, rootPath, w0Root("oveng", ""), 0o600)

	// No engines.d exists on disk; an overlay-only drop-in is picked up.
	userDropDir := filepath.Join(xdg, "voicego", "engines.d")
	ovPath := filepath.Join(userDropDir, "oveng.toml")
	loaded, err := LoadWithOverlay(t.Context(), rootPath, Overlay{
		ovPath: []byte(w0DropInContent("oveng", "load = \"lazy\"\n")),
	})
	if err != nil {
		t.Fatalf("LoadWithOverlay overlay-only drop-in: %v", err)
	}
	if len(loaded.Root.Engines.Engine) != 1 {
		t.Fatalf("engines = %+v, want oveng", loaded.Root.Engines.Engine)
	}
	e := loaded.Root.Engines.Engine[0]
	if e.Name != "oveng" || !e.DropIn || e.Load != LoadLazyToken {
		t.Errorf("overlay drop-in engine = %+v", e)
	}
	if e.SourcePath != normalizeOverlayPath(ovPath) || e.DropInPath != normalizeOverlayPath(ovPath) {
		t.Errorf("overlay drop-in provenance = %+v", e)
	}
	if len(loaded.Inputs) != 2 || loaded.Inputs[0].Kind != InputDropIn && loaded.Inputs[1].Kind != InputDropIn {
		t.Errorf("inputs = %+v, want root + overlay drop-in", loaded.Inputs)
	}

	// Overlay bytes override an existing disk drop-in.
	systemDir := filepath.Join(rootDir, "engines.d")
	w0Mkdir(t, systemDir, 0o755)
	diskPath := filepath.Join(systemDir, "disk.toml")
	w0Write(t, diskPath, w0DropInContent("disk", "load = \"eager\"\n"), 0o644)
	loaded, err = LoadWithOverlay(t.Context(), rootPath, Overlay{
		diskPath: []byte(w0DropInContent("disk", "load = \"lazy\"\n")),
	})
	if err != nil {
		t.Fatalf("LoadWithOverlay override drop-in: %v", err)
	}
	if len(loaded.Root.Engines.Engine) != 1 || loaded.Root.Engines.Engine[0].Load != LoadLazyToken {
		t.Fatalf("overridden drop-in = %+v, want lazy", loaded.Root.Engines.Engine)
	}
	// The overlay must not bypass disk file permission checks.
	if err := os.Chmod(diskPath, 0o666); err != nil {
		t.Fatalf("chmod disk: %v", err)
	}
	_, err = LoadWithOverlay(t.Context(), rootPath, Overlay{
		diskPath: []byte(w0DropInContent("disk", "load = \"lazy\"\n")),
	})
	w0WantError(t, err, "group/world writable")
}

func TestDropIn_DirectoryAndFileValidation(t *testing.T) {
	cases := []struct {
		name         string
		setup        func(t *testing.T, base, systemDir string)
		wantErr      string
		wantEngine   string
		wantNoEngine bool
	}{
		{
			name: "world-writable dir",
			setup: func(t *testing.T, base, systemDir string) {
				w0Mkdir(t, systemDir, 0o777)
			},
			wantErr: "group/world writable",
		},
		{
			name: "group-writable dir",
			setup: func(t *testing.T, base, systemDir string) {
				w0Mkdir(t, systemDir, 0o775)
			},
			wantErr: "group/world writable",
		},
		{
			name: "dir is regular file",
			setup: func(t *testing.T, base, systemDir string) {
				w0Write(t, systemDir, "not a dir\n", 0o644)
			},
			wantErr: "not a directory",
		},
		{
			name: "dangling dir symlink",
			setup: func(t *testing.T, base, systemDir string) {
				if err := os.Symlink(filepath.Join(base, "missing-target"), systemDir); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			wantErr: "dangling symlink",
		},
		{
			name: "symlink to valid dir allowed",
			setup: func(t *testing.T, base, systemDir string) {
				real := filepath.Join(base, "real-engines.d")
				w0Mkdir(t, real, 0o755)
				w0Write(t, filepath.Join(real, "good.toml"), w0DropInContent("good", ""), 0o644)
				if err := os.Symlink(real, systemDir); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			wantEngine: "good",
		},
		{
			name: "world-writable file",
			setup: func(t *testing.T, base, systemDir string) {
				w0Mkdir(t, systemDir, 0o755)
				w0Write(t, filepath.Join(systemDir, "foo.toml"), w0DropInContent("foo", ""), 0o666)
			},
			wantErr: "group/world writable",
		},
		{
			name: "group-writable file",
			setup: func(t *testing.T, base, systemDir string) {
				w0Mkdir(t, systemDir, 0o755)
				w0Write(t, filepath.Join(systemDir, "foo.toml"), w0DropInContent("foo", ""), 0o664)
			},
			wantErr: "group/world writable",
		},
		{
			name: "symlink file rejected",
			setup: func(t *testing.T, base, systemDir string) {
				w0Mkdir(t, systemDir, 0o755)
				target := filepath.Join(base, "target.toml")
				w0Write(t, target, w0DropInContent("foo", ""), 0o644)
				if err := os.Symlink(target, filepath.Join(systemDir, "foo.toml")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			wantErr: "symlink not allowed",
		},
		{
			name: "non-regular file",
			setup: func(t *testing.T, base, systemDir string) {
				w0Mkdir(t, systemDir, 0o755)
				w0Mkdir(t, filepath.Join(systemDir, "foo.toml"), 0o755)
			},
			wantErr: "not a regular file",
		},
		{
			name: "oversize file",
			setup: func(t *testing.T, base, systemDir string) {
				w0Mkdir(t, systemDir, 0o755)
				pad := strings.Repeat("#", maxDropInSize+1) + "\n"
				w0Write(t, filepath.Join(systemDir, "foo.toml"), pad+w0DropInContent("foo", ""), 0o644)
			},
			wantErr: "exceeds",
		},
		{
			name: "non-toml entries ignored",
			setup: func(t *testing.T, base, systemDir string) {
				w0Mkdir(t, systemDir, 0o755)
				w0Write(t, filepath.Join(systemDir, "README.md"), "not a config\n", 0o644)
				w0Write(t, filepath.Join(systemDir, "ignored.toml.bak"), "not a config\n", 0o644)
			},
			wantNoEngine: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, _, _ := w0IsolateEnv(t)
			rootDir := filepath.Join(base, "conf")
			rootPath := filepath.Join(rootDir, "voicego.toml")
			w0Write(t, rootPath, w0Root("rooteng", ""), 0o600)
			systemDir := filepath.Join(rootDir, "engines.d")
			tc.setup(t, base, systemDir)

			loaded, err := Load(t.Context(), rootPath)
			if tc.wantErr != "" {
				w0WantError(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if tc.wantNoEngine && len(loaded.Root.Engines.Engine) != 0 {
				t.Errorf("engines = %+v, want none", loaded.Root.Engines.Engine)
			}
			if tc.wantEngine != "" {
				if len(loaded.Root.Engines.Engine) != 1 ||
					loaded.Root.Engines.Engine[0].Name != tc.wantEngine {
					t.Errorf("engines = %+v, want %q", loaded.Root.Engines.Engine, tc.wantEngine)
				}
			}
		})
	}
}

func TestDropIn_StrictDecode(t *testing.T) {
	cases := []struct {
		name    string
		file    string
		content string
		wantSub string
	}{
		{
			name:    "unknown engine key",
			file:    "foo.toml",
			content: "[[engines.engine]]\nname = \"foo\"\nbogus = 1\n",
			wantSub: "unknown key",
		},
		{
			name:    "global plugin_dir rejected",
			file:    "foo.toml",
			content: "[engines]\nplugin_dir = \"/opt/plugins\"\n[[engines.engine]]\nname = \"foo\"\n",
			wantSub: "root-only",
		},
		{
			name:    "global recovery rejected",
			file:    "foo.toml",
			content: "[engines]\nrecovery_cooldown = \"5s\"\n[[engines.engine]]\nname = \"foo\"\n",
			wantSub: "root-only",
		},
		{
			name:    "unexpected top table",
			file:    "other.toml",
			content: "[other]\nx = 1\n[[engines.engine]]\nname = \"other\"\n",
			wantSub: "unexpected key",
		},
		{
			name:    "name mismatch filename",
			file:    "foo.toml",
			content: "[[engines.engine]]\nname = \"bar\"\n",
			wantSub: "must match filename stem",
		},
		{
			name:    "invalid name grammar",
			file:    "bad name.toml",
			content: "[[engines.engine]]\nname = \"bad name\"\n",
			wantSub: "invalid engine name",
		},
		{
			name:    "name too long",
			file:    strings.Repeat("a", MaxEngineNameLen+1) + ".toml",
			content: "[[engines.engine]]\nname = \"" + strings.Repeat("a", MaxEngineNameLen+1) + "\"\n",
			wantSub: "exceeds max length",
		},
		{
			name:    "zero stanzas",
			file:    "empty.toml",
			content: "# no engine here\n",
			wantSub: "expected exactly one",
		},
		{
			name:    "two stanzas",
			file:    "two.toml",
			content: "[[engines.engine]]\nname = \"two\"\n\n[[engines.engine]]\nname = \"two\"\n",
			wantSub: "expected exactly one",
		},
		{
			name:    "empty name",
			file:    ".toml",
			content: "[[engines.engine]]\nname = \"\"\n",
			wantSub: "engine name must be set",
		},
		{
			name:    "nested table key",
			file:    "foo.toml",
			content: "[[engines.engine]]\nname = \"foo\"\nconfig = { a = 1 }\n",
			wantSub: "nested table/array",
		},
		{
			name:    "wrong engine type",
			file:    "foo.toml",
			content: "[engines]\nengine = \"foo\"\n",
			wantSub: "must be an array of tables",
		},
		{
			name:    "unknown top-level scalar",
			file:    "foo.toml",
			content: "plugin_dir = \"/x\"\n[[engines.engine]]\nname = \"foo\"\n",
			wantSub: "unexpected key",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, _, _ := w0IsolateEnv(t)
			rootDir := filepath.Join(base, "conf")
			rootPath := filepath.Join(rootDir, "voicego.toml")
			w0Write(t, rootPath, w0Root("rooteng", ""), 0o600)
			systemDir := filepath.Join(rootDir, "engines.d")
			w0Mkdir(t, systemDir, 0o755)
			w0Write(t, filepath.Join(systemDir, tc.file), tc.content, 0o644)

			_, err := Load(t.Context(), rootPath)
			w0WantError(t, err, tc.wantSub)
		})
	}
}
