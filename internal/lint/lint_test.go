package lint

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voicego/internal/config"
)

type rootFixture struct {
	dir        string
	rootPath   string
	engineCfg  string
	outputPath string
}

func writeRootFixture(t *testing.T, mutate func(root []byte) []byte) rootFixture {
	t.Helper()
	dir := t.TempDir()
	engineCfg := filepath.Join(dir, "engine.toml")
	if err := os.WriteFile(engineCfg, []byte("name = \"eng\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outputPath := filepath.Join(dir, "out.toml")
	if err := os.WriteFile(outputPath, []byte("name = \"null\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := "[server]\nlog_level = \"warn\"\nqueue_size = 8\n\n" +
		"[transports.unix]\nenabled = true\npath = \"/tmp/lint-overlay.sock\"\n\n" +
		"[defaults]\nengine = \"eng\"\nlanguage = \"en\"\nvoice = \"default\"\noutput_module = \"null\"\n\n" +
		"[engines]\nplugin_dir = \"/nonexistent\"\n\n" +
		"[[engines.engine]]\nname = \"eng\"\nenabled = true\nload = \"eager\"\nconfig = \"" + engineCfg + "\"\n\n" +
		"[[include.output]]\npath = \"" + outputPath + "\"\n"
	data := []byte(root)
	if mutate != nil {
		data = mutate(data)
	}
	rootPath := filepath.Join(dir, "voicegod.toml")
	if err := os.WriteFile(rootPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return rootFixture{dir: dir, rootPath: rootPath, engineCfg: engineCfg, outputPath: outputPath}
}

func TestRun_MissingRootConfig(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing.toml")
	res, err := Run(context.Background(), Options{RootPath: root, Timeout: 2 * time.Second})
	if err == nil {
		t.Fatal("Run accepted missing config")
	}
	if !strings.Contains(err.Error(), "load config "+root) {
		t.Fatalf("unexpected error %v", err)
	}
	if res == nil || len(res.Diagnostics) == 0 || res.Diagnostics[0].Severity != SeverityError {
		t.Fatalf("expected error diagnostic, got %+v", res)
	}
}

func TestRun_OverlayRootCandidateInvalidParseErrorRemaps(t *testing.T) {
	f := writeRootFixture(t, nil)
	candidate := "this is not = [valid toml\n"
	res, err := Run(context.Background(), Options{
		RootPath: f.rootPath,
		Overlay:  map[string][]byte{f.rootPath: []byte(candidate)},
		WorkDir:  filepath.Join(f.dir, "rt"),
		Timeout:  2 * time.Second,
	})
	if err == nil {
		t.Fatal("Run accepted invalid overlay root candidate")
	}
	if !strings.Contains(err.Error(), f.rootPath) {
		t.Fatalf("error %q does not mention logical root path %q", err.Error(), f.rootPath)
	}
	if strings.Contains(err.Error(), "voicego-lint-") {
		t.Fatalf("error leaks staging path: %v", err)
	}
	if res == nil || len(res.Diagnostics) == 0 {
		t.Fatalf("expected diagnostics, got %+v", res)
	}
	// Original user file must remain untouched.
	disk, _ := os.ReadFile(f.rootPath)
	if !strings.Contains(string(disk), "language = \"en\"") {
		t.Fatalf("user config was modified: %q", disk)
	}
}

func TestRun_OverlayValidationDiagnostics(t *testing.T) {
	f := writeRootFixture(t, nil)
	// Candidate root changes defaults.engine to an unknown engine: fast
	// config.Validate fails before any plugin spawn. Run must still expose
	// structured diagnostics and the resulting Loaded overlay.
	badRoot := `[server]
log_level = "warn"
queue_size = 8

[transports.unix]
enabled = true
path = "/tmp/lint-overlay.sock"

[defaults]
engine = "ghost"
language = "en"
voice = "default"
output_module = "null"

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
	res, err := Run(context.Background(), Options{
		RootPath: f.rootPath,
		Overlay:  map[string][]byte{f.rootPath: []byte(badRoot)},
		WorkDir:  filepath.Join(f.dir, "rt"),
		Timeout:  5 * time.Second,
		Logger:   slog.New(slog.DiscardHandler),
	})
	if err == nil {
		t.Fatal("Run accepted unknown defaults.engine")
	}
	if !strings.Contains(err.Error(), "validate config "+f.rootPath) {
		t.Fatalf("unexpected error: %v", err)
	}
	if res == nil || res.Loaded == nil {
		t.Fatalf("expected Loaded overlay result, got %+v", res)
	}
	if res.Loaded.Root.Defaults.Engine != "ghost" {
		t.Fatalf("overlay Loaded defaults.engine = %q, want ghost", res.Loaded.Root.Defaults.Engine)
	}
	if len(res.Diagnostics) == 0 {
		t.Fatal("expected structured validation diagnostics")
	}
	found := false
	for _, d := range res.Diagnostics {
		if d.Severity == SeverityError && strings.Contains(d.Message, "ghost") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no diagnostic mentioning ghost: %+v", res.Diagnostics)
	}
}

func TestAutoOutputCandidatesAndReport(t *testing.T) {
	loaded := &config.Loaded{
		Root: config.Root{
			Defaults: config.DefaultsSection{OutputModule: config.OutputModuleAuto},
			Engines: config.EnginesSection{Engine: []config.EngineV2Spec{
				{Name: "eng", Enabled: true, OutputModule: config.OutputModuleAuto},
				{Name: "off", Enabled: false, OutputModule: config.OutputModuleAuto},
			}},
		},
		Outputs: []config.Output{
			{Name: "null"},
			{Name: "alsa"},
			{Name: "jack2"},
			{Name: "pipewire"},
			{Name: "alsa", Endpoint: "hw:1"},
			{Name: "alsaa"},
		},
	}
	got := AutoOutputCandidates(loaded)
	want := []string{"pipewire", "alsa", "hw:1", "jack2", "null"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	var buf bytes.Buffer
	var logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	got2 := ReportAutoOutputModules(loaded, logger)
	if strings.Join(got2, ",") != strings.Join(want, ",") {
		t.Fatalf("ReportAutoOutputModules returned %v, want %v", got2, want)
	}
	out := buf.String()
	if !strings.Contains(out, "output_module auto candidates") ||
		!strings.Contains(out, "source=defaults") || !strings.Contains(out, "source=engine:eng") ||
		strings.Contains(out, "engine:off") {
		t.Fatalf("unexpected auto log output:\n%s", out)
	}
}

func TestCheckGlobalDefaults(t *testing.T) {
	loaded := &config.Loaded{
		Root: config.Root{
			Defaults: config.DefaultsSection{Engine: "ghost", OutputModule: "phantom"},
			Engines:  config.EnginesSection{Engine: []config.EngineV2Spec{{Name: "real", Enabled: true}}},
		},
	}
	var diags []Diagnostic
	issues := checkGlobalDefaults(loaded, func(sev Severity, path, msg string) {
		diags = append(diags, Diagnostic{Severity: sev, Path: path, Message: msg})
	})
	if len(issues) != 2 {
		t.Fatalf("issues = %v, want 2", issues)
	}
	if issues[0] != `[defaults].engine="ghost" does not match any enabled [[engines.engine]] name` {
		t.Fatalf("issue[0] = %q", issues[0])
	}
	if issues[1] != `[defaults].output_module="phantom" does not match any loaded [[include.output]] sink` {
		t.Fatalf("issue[1] = %q", issues[1])
	}
	if len(diags) != 2 || diags[0].Severity != SeverityError {
		t.Fatalf("diags = %+v", diags)
	}
}
