// Command voicego-plugin is the developer CLI for voicego engine plugins
// (ADR-0007 §2.8.3, docs/PLUGIN_DEV.md).
//
// Subcommands:
//
//	voicego-plugin init <name> [--dir PATH] [--voicego PATH] [--force]
//	voicego-plugin check <binary> [--config PATH] [--json]
//
// init scaffolds a nested external Go module that depends on the public voicego
// packages only (pkg/api/engine/v1, pkg/api/types, pkg/sdk/engine) with a
// replace directive pointing at the supplied or detected voicego checkout.
//
// check runs the public black-box conformance kit (pkg/sdk/engine/enginetest)
// against a built voicego-engine-<name> binary and exits non-zero on failure.
// It never touches audio devices, a running daemon or production paths.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"voicego/pkg/sdk/engine/enginetest"
)

const usageText = `voicego-plugin — voicego engine plugin developer tool

Usage:
  voicego-plugin init <name> [--dir PATH] [--voicego PATH] [--force]
  voicego-plugin check <binary> [--config PATH] [--json]
  voicego-plugin help

Commands:
  init    Scaffold a nested external engine plugin module for <name>.
          --dir PATH     destination directory (default ./voicego-engine-<name>)
          --voicego PATH voicego checkout used by the replace directive
                         (default: detected from 'go env GOMOD')
          --force        overwrite existing scaffold files
  check   Run the v1.3 black-box conformance checks against a built plugin
          binary named voicego-engine-<name>.
          --config PATH  optional plugin config passed in VOICEGO_PLUGIN_CONFIG
          --json         emit a machine-readable JSON result

Exit codes: 0 success, 1 check/init failure, 2 usage error.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usageText)
		return 2
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usageText)
		return 0
	case "init":
		return runInit(args[1:], stdout, stderr)
	case "check":
		return runCheck(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "voicego-plugin: unknown command %q\n\n", args[0])
		fmt.Fprint(stderr, usageText)
		return 2
	}
}

func initUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: voicego-plugin init <name> [--dir PATH] [--voicego PATH] [--force]

Scaffold an external voicego engine plugin module named <name>.
`)
}

func checkUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: voicego-plugin check <binary> [--config PATH] [--json]

Run the v1.3 black-box conformance checks against a built
voicego-engine-<name> plugin binary. Synthesize probe phrases are selected
from the catalog language: ru* languages use Cyrillic phrases, others keep
the English phrase.
`)
}

func takeFlagValue(args []string, i int, flagName, inline string, hasInline bool) (string, int, error) {
	if hasInline {
		return inline, i, nil
	}
	if i+1 >= len(args) {
		return "", i, fmt.Errorf("flag %s requires a value", flagName)
	}
	return args[i+1], i + 1, nil
}

func runInit(args []string, stdout, stderr io.Writer) int {
	var (
		name       string
		dir        string
		voicego    string
		force      bool
		positional []string
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			initUsage(stdout)
			return 0
		case a == "--force" || a == "-force":
			force = true
		case a == "--dir" || a == "-dir":
			v, ni, err := takeFlagValue(args, i, a, "", false)
			if err != nil {
				fmt.Fprintf(stderr, "voicego-plugin init: %v\n", err)
				initUsage(stderr)
				return 2
			}
			dir, i = v, ni
		case strings.HasPrefix(a, "--dir="):
			dir = strings.TrimPrefix(a, "--dir=")
		case a == "--voicego" || a == "-voicego":
			v, ni, err := takeFlagValue(args, i, a, "", false)
			if err != nil {
				fmt.Fprintf(stderr, "voicego-plugin init: %v\n", err)
				initUsage(stderr)
				return 2
			}
			voicego, i = v, ni
		case strings.HasPrefix(a, "--voicego="):
			voicego = strings.TrimPrefix(a, "--voicego=")
		case strings.HasPrefix(a, "-"):
			fmt.Fprintf(stderr, "voicego-plugin init: unknown flag %q\n", a)
			initUsage(stderr)
			return 2
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, "voicego-plugin init: exactly one <name> is required")
		initUsage(stderr)
		return 2
	}
	name = positional[0]
	if !validEngineName(name) {
		fmt.Fprintf(stderr, "voicego-plugin init: invalid engine name %q (want [A-Za-z0-9][A-Za-z0-9._-]*)\n", name)
		return 2
	}
	if dir == "" {
		dir = filepath.Join(".", "voicego-engine-"+name)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		fmt.Fprintf(stderr, "voicego-plugin init: resolve --dir: %v\n", err)
		return 1
	}
	root, err := resolveVoicegoRoot(voicego)
	if err != nil {
		fmt.Fprintf(stderr, "voicego-plugin init: %v\n", err)
		return 1
	}
	if err := scaffoldModule(absDir, name, root, force); err != nil {
		fmt.Fprintf(stderr, "voicego-plugin init: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Scaffolded voicego-engine-%s in %s (replace voicego => %s)\n", name, absDir, root)
	fmt.Fprintf(stdout, "Build:  cd %s && go build -o voicego-engine-%s .\n", absDir, name)
	fmt.Fprintf(stdout, "Check:  voicego-plugin check %s --config %s\n",
		filepath.Join(absDir, "voicego-engine-"+name), filepath.Join(absDir, name+".toml"))
	return 0
}

type fatalTB struct{}

// cliTB implements the small testing.TB surface the public conformance kit
// uses (Helper/Errorf/Fatalf/Logf/Cleanup). Embedding testing.TB promotes the
// interface's unexported marker method so cliTB satisfies testing.TB; every
// exported method used by enginetest is overridden below. Fatalf/Fatal abort
// the check via panic (recovered at the CLI boundary) so deferred plugin
// cleanup in CheckBinary still runs.
type cliTB struct {
	testing.TB
	mu      sync.Mutex
	failed  bool
	skipped bool
	errs    []string
	logs    []string
	cleanup []func()
}

var _ testing.TB = (*cliTB)(nil)

func (t *cliTB) Helper() {}
func (t *cliTB) Errorf(format string, args ...any) {
	t.mu.Lock()
	t.failed = true
	t.errs = append(t.errs, fmt.Sprintf(format, args...))
	t.mu.Unlock()
}
func (t *cliTB) Error(args ...any) {
	t.mu.Lock()
	t.failed = true
	t.errs = append(t.errs, fmt.Sprint(args...))
	t.mu.Unlock()
}
func (t *cliTB) Fail() {
	t.mu.Lock()
	t.failed = true
	t.mu.Unlock()
}
func (t *cliTB) FailNow() {
	t.Fail()
	panic(fatalTB{})
}
func (t *cliTB) Fatal(args ...any) {
	t.Error(args...)
	panic(fatalTB{})
}
func (t *cliTB) Fatalf(format string, args ...any) {
	t.Errorf(format, args...)
	panic(fatalTB{})
}
func (t *cliTB) Failed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failed
}
func (t *cliTB) Logf(format string, args ...any) {
	t.mu.Lock()
	t.logs = append(t.logs, fmt.Sprintf(format, args...))
	t.mu.Unlock()
}
func (t *cliTB) Log(args ...any) {
	t.mu.Lock()
	t.logs = append(t.logs, fmt.Sprint(args...))
	t.mu.Unlock()
}
func (t *cliTB) Cleanup(f func()) {
	t.mu.Lock()
	t.cleanup = append(t.cleanup, f)
	t.mu.Unlock()
}
func (t *cliTB) Name() string { return "voicego-plugin-check" }
func (t *cliTB) Skipped() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.skipped
}
func (t *cliTB) Skip(args ...any) {
	t.mu.Lock()
	t.skipped = true
	t.logs = append(t.logs, fmt.Sprint(args...))
	t.mu.Unlock()
}
func (t *cliTB) Skipf(format string, args ...any) {
	t.mu.Lock()
	t.skipped = true
	t.logs = append(t.logs, fmt.Sprintf(format, args...))
	t.mu.Unlock()
}
func (t *cliTB) SkipNow() {
	t.mu.Lock()
	t.skipped = true
	t.mu.Unlock()
	panic(fatalTB{})
}
func (t *cliTB) Setenv(key, value string) {
	old, had := os.LookupEnv(key)
	if err := os.Setenv(key, value); err != nil {
		t.Errorf("Setenv(%q): %v", key, err)
		return
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}
func (t *cliTB) TempDir() string {
	dir, err := os.MkdirTemp("", "voicego-plugin-check-")
	if err != nil {
		t.Errorf("TempDir: %v", err)
		return os.TempDir()
	}
	_ = os.Chmod(dir, 0o755)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
func (t *cliTB) Context() context.Context { return context.Background() }
func (t *cliTB) Deadline() (time.Time, bool) {
	return time.Time{}, false
}
func (t *cliTB) Output() io.Writer   { return io.Discard }
func (t *cliTB) ArtifactDir() string { return t.TempDir() }
func (t *cliTB) Attr(string, string) {}
func (t *cliTB) Chdir(string)        {}
func (t *cliTB) Parallel()           {}

func (t *cliTB) runCleanups() {
	t.mu.Lock()
	fns := append([]func(){}, t.cleanup...)
	t.cleanup = nil
	t.mu.Unlock()
	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
}

func (t *cliTB) snapshot() (failed bool, errs, logs []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failed, append([]string(nil), t.errs...), append([]string(nil), t.logs...)
}

type checkResult struct {
	OK     bool     `json:"ok"`
	Binary string   `json:"binary"`
	Config string   `json:"config,omitempty"`
	Errors []string `json:"errors,omitempty"`
}

func runCheck(args []string, stdout, stderr io.Writer) int {
	var (
		binary     string
		configPath string
		asJSON     bool
		positional []string
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			checkUsage(stdout)
			return 0
		case a == "--json" || a == "-json":
			asJSON = true
		case a == "--config" || a == "-config":
			v, ni, err := takeFlagValue(args, i, a, "", false)
			if err != nil {
				fmt.Fprintf(stderr, "voicego-plugin check: %v\n", err)
				checkUsage(stderr)
				return 2
			}
			configPath, i = v, ni
		case strings.HasPrefix(a, "--config="):
			configPath = strings.TrimPrefix(a, "--config=")
		case strings.HasPrefix(a, "-"):
			fmt.Fprintf(stderr, "voicego-plugin check: unknown flag %q\n", a)
			checkUsage(stderr)
			return 2
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, "voicego-plugin check: exactly one <binary> is required")
		checkUsage(stderr)
		return 2
	}
	binary = positional[0]

	tb := &cliTB{}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(fatalTB); !ok {
					tb.Errorf("voicego-plugin check: unexpected panic: %v", r)
				}
			}
			tb.runCleanups()
		}()
		enginetest.CheckBinary(tb, binary, configPath)
	}()

	failed, errs, _ := tb.snapshot()
	res := checkResult{OK: !failed, Binary: binary, Config: configPath, Errors: errs}
	if res.OK {
		res.Errors = nil
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(res); err != nil {
			fmt.Fprintf(stderr, "voicego-plugin check: encode json: %v\n", err)
			return 1
		}
	} else if res.OK {
		fmt.Fprintf(stdout, "OK: %s passed the v1.3 conformance checks\n", binary)
	} else {
		fmt.Fprintf(stderr, "FAIL: %s failed the v1.3 conformance checks (%d issue(s)):\n", binary, len(errs))
		for _, e := range errs {
			fmt.Fprintf(stderr, "  - %s\n", e)
		}
	}
	if res.OK {
		return 0
	}
	return 1
}

// resolveVoicegoRoot returns the absolute voicego checkout path for the
// scaffold's replace directive, either from --voicego or via `go env GOMOD`.
func resolveVoicegoRoot(flagPath string) (string, error) {
	if flagPath != "" {
		abs, err := filepath.Abs(flagPath)
		if err != nil {
			return "", fmt.Errorf("resolve --voicego %q: %w", flagPath, err)
		}
		if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
			return "", fmt.Errorf("--voicego %q is not a directory", flagPath)
		}
		return abs, nil
	}
	cmd := exec.Command("go", "env", "GOMOD")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("cannot detect voicego checkout (go env GOMOD: %v); pass --voicego PATH", err)
	}
	gomod := strings.TrimSpace(string(out))
	if gomod == "" || gomod == os.DevNull || filepath.Base(gomod) != "go.mod" {
		return "", errors.New("cannot detect voicego checkout from `go env GOMOD`; pass --voicego PATH")
	}
	return filepath.Dir(gomod), nil
}

// validEngineName mirrors the frozen v2.2 engine name set.
func validEngineName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			(i > 0 && (c == '.' || c == '_' || c == '-'))
		if !ok {
			return false
		}
	}
	return true
}

// scaffoldModule writes the nested external module files. It refuses to
// overwrite any existing target file unless force is true.
func scaffoldModule(dir, name, voicegoRoot string, force bool) error {
	goMod, err := scaffoldGoMod(voicegoRoot, name)
	if err != nil {
		return err
	}
	files := []struct {
		name    string
		content string
		mode    os.FileMode
	}{
		{"go.mod", goMod, 0o644},
		{"main.go", strings.ReplaceAll(scaffoldMain, "{{NAME}}", name), 0o644},
		{name + ".toml", scaffoldConfig, 0o644},
		{"README.md", strings.ReplaceAll(scaffoldReadme, "{{NAME}}", name), 0o644},
	}
	if sum, err := os.ReadFile(filepath.Join(voicegoRoot, "go.sum")); err == nil {
		files = append(files, struct {
			name    string
			content string
			mode    os.FileMode
		}{"go.sum", string(sum), 0o644})
	}
	if !force {
		var existing []string
		for _, f := range files {
			p := filepath.Join(dir, f.name)
			if _, err := os.Lstat(p); err == nil {
				existing = append(existing, p)
			} else if !os.IsNotExist(err) {
				return fmt.Errorf("stat %s: %w", p, err)
			}
		}
		if len(existing) > 0 {
			return fmt.Errorf("refusing to overwrite existing file(s) (use --force): %s", strings.Join(existing, ", "))
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	for _, f := range files {
		p := filepath.Join(dir, f.name)
		if err := os.WriteFile(p, []byte(f.content), f.mode); err != nil {
			return fmt.Errorf("write %s: %w", p, err)
		}
	}
	return nil
}

// rootOnlyModules are requirements used only by voicegod/internal packages;
// external engine modules do not need them. Everything else in the checkout's
// go.mod is copied verbatim so public-package dependency pins cannot drift.
var rootOnlyModules = map[string]bool{
	"github.com/BurntSushi/toml":             true,
	"github.com/fsnotify/fsnotify":           true,
	"github.com/k2-fsa/sherpa-onnx-go-linux": true,
}

// scaffoldGoMod builds go.mod from the checkout's root go.mod require blocks
// (preserving exact pinned versions, minus root-only modules) plus the local
// replace directive.
func scaffoldGoMod(voicegoRoot, name string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(voicegoRoot, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("read voicego go.mod in %s: %w", voicegoRoot, err)
	}
	var (
		b         strings.Builder
		goLine    string
		requires  []string
		inRequire bool
	)
	addRequire := func(entry string) {
		fields := strings.Fields(entry)
		if len(fields) >= 2 && rootOnlyModules[fields[0]] {
			return
		}
		requires = append(requires, entry)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		trim := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trim, "go "):
			goLine = trim
		case strings.HasPrefix(trim, "require ("):
			inRequire = true
		case inRequire:
			if trim == ")" {
				inRequire = false
				continue
			}
			if trim != "" && !strings.HasPrefix(trim, "//") {
				addRequire(trim)
			}
		case strings.HasPrefix(trim, "require "):
			addRequire(strings.TrimPrefix(trim, "require "))
		}
	}
	if goLine == "" {
		goLine = "go 1.26.0"
	}
	fmt.Fprintf(&b, "module example.com/voicego-engine-%s\n\n", name)
	b.WriteString(goLine + "\n\n")
	b.WriteString("require voicego v0.0.0\n\n")
	if len(requires) > 0 {
		b.WriteString("require (\n")
		for _, r := range requires {
			b.WriteString("\t" + r + "\n")
		}
		b.WriteString(")\n")
	}
	fmt.Fprintf(&b, "\nreplace voicego => %s\n", voicegoRoot)
	return b.String(), nil
}

const scaffoldConfig = `# Optional config for this engine plugin. The host passes this path in
# VOICEGO_PLUGIN_CONFIG when [[engines.engine]].config is set; when omitted the
# plugin uses the built-in defaults below.
sample_rate = 22050
duration_ms = 100
`

const scaffoldReadme = `# voicego-engine-{{NAME}}

External voicego engine plugin scaffold generated by ` + "`voicego-plugin init`" + `.

## Build

    go build -o voicego-engine-{{NAME}} .

## Test / conformance

    go test ./...

    # black-box conformance against the built binary
    voicego-plugin check ./voicego-engine-{{NAME}} --config {{NAME}}.toml

## Install and configure

Install the binary (mode 0755, not group/world-writable) into any voicego
search directory: ` + "`$XDG_DATA_HOME/voicego/plugins`" + ` (or
` + "`$HOME/.local/share/voicego/plugins`" + `), ` + "`/usr/local/libexec/voicego`" + `, or
` + "`/usr/libexec/voicego`" + `, then add an entry to voicegod.toml:

    [[engines.engine]]
    name = "{{NAME}}"
    enabled = true
    load = "eager"
    validate = "warn"
    # config = "/path/to/{{NAME}}.toml"   # optional; built-in defaults apply when omitted

Validate the daemon configuration with:

    voicegod --lint --config /path/to/voicegod.toml

The module uses a local ` + "`replace voicego => ...`" + ` directive; keep it pointed at
your voicego checkout (or use a go.work file) when building out of tree.
`

const scaffoldMain = `// Command voicego-engine-{{NAME}} is a minimal voicego engine plugin scaffold.
//
// It implements the public pkg/sdk/engine Engine interface and emits mono S16LE
// silence. The binary must be named voicego-engine-{{NAME}} so it matches
// EngineInfo.Name = "{{NAME}}" (ADR-0007 §2.2 rule 4).
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
	enginesdk "voicego/pkg/sdk/engine"
)

const (
	engineName        = "{{NAME}}"
	defaultSampleRate = 22050
	defaultDurationMS = 100
	blockMillis       = 20
)

type config struct {
	sampleRate uint32
	durationMS uint32
}

func defaultConfig() config {
	return config{sampleRate: defaultSampleRate, durationMS: defaultDurationMS}
}

func loadConfig() (config, error) {
	cfg := defaultConfig()
	data, err := enginesdk.ConfigBytes()
	if errors.Is(err, enginesdk.ErrNoConfig) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return cfg, fmt.Errorf("line %d: expected key = value", i+1)
		}
		key = strings.TrimSpace(key)
		value = strings.Trim(strings.TrimSpace(value), "\"'")
		switch key {
		case "sample_rate":
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil || n == 0 || n > 384000 {
				return cfg, fmt.Errorf("line %d: invalid sample_rate %q", i+1, value)
			}
			cfg.sampleRate = uint32(n)
		case "duration_ms":
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil || n == 0 || n > 60000 {
				return cfg, fmt.Errorf("line %d: invalid duration_ms %q", i+1, value)
			}
			cfg.durationMS = uint32(n)
		default:
			return cfg, fmt.Errorf("line %d: unknown key %q", i+1, key)
		}
	}
	return cfg, nil
}

type engine struct {
	cfg config
}

var _ enginesdk.Engine = (*engine)(nil)

func (e *engine) Info(_ context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:           engineName,
		PluginVersion:  "0.1.0",
		LibraryVersion: "none ({{NAME}} scaffold silence)",
		Caps: &enginev1.Capabilities{
			SupportsCancel:     false,
			SupportsIndexMarks: true,
			SupportsSsml:       false,
			SupportsProgress:   false,
			ReentrantSynthesis: true,
			SharingMode:        enginev1.SharingMode_SHARING_SHARED,
		},
		DefaultFormat:   enginev1.PCMFormat_PCM_S16LE,
		DefaultVoice:    engineName + "-default",
		DefaultLanguage: "en-US",
	}, nil
}

func (e *engine) Languages(_ context.Context) ([]*enginev1.Language, error) {
	return []*enginev1.Language{{Code: "en-US", Name: "English (US)"}}, nil
}

func (e *engine) Voices(_ context.Context, language string) ([]*enginev1.Voice, error) {
	all := []*enginev1.Voice{{
		Name:       engineName + "-default",
		Language:   "en-US",
		SampleRate: e.cfg.sampleRate,
	}}
	if language == "" {
		return all, nil
	}
	out := make([]*enginev1.Voice, 0, len(all))
	for _, v := range all {
		if apitypes.MatchLanguage(v.Language, language) {
			out = append(out, v)
		}
	}
	return out, nil
}

func (e *engine) Validate(_ context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
	var missing []string
	if v := req.GetVoice(); v != "" && v != engineName+"-default" {
		missing = append(missing, "voice "+v)
	}
	if l := req.GetLanguage(); l != "" && !apitypes.MatchLanguage(l, "en-US") {
		missing = append(missing, "language "+l)
	}
	if len(missing) > 0 {
		return &enginev1.ValidationResult{Valid: false, Detail: "unknown voice/language", Missing: missing}, nil
	}
	return &enginev1.ValidationResult{Valid: true}, nil
}

func (e *engine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	if err := sink.Mark("start"); err != nil {
		return err
	}
	frames := int(e.cfg.sampleRate) * blockMillis / 1000
	if frames <= 0 {
		frames = 1
	}
	block := make([]byte, frames*2) // mono S16LE silence
	totalBlocks := (int(e.cfg.durationMS) + blockMillis - 1) / blockMillis
	for i := 0; i < totalBlocks; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sink.WritePCM(block, e.cfg.sampleRate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
	}
	return nil
}

func (e *engine) Cancel(_ context.Context, _ string) (bool, error) {
	// The host stops synthesis by cancelling the Synthesize context.
	return false, nil
}

func (e *engine) Shutdown(_ context.Context) error { return nil }

func main() {
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "voicego-engine-"+engineName+": config: %v\n", err)
		os.Exit(1)
	}
	enginesdk.Serve(enginesdk.Adapt(&engine{cfg: cfg}))
}
`
