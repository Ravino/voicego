package configedit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"voicego/internal/lint"
	enginehost "voicego/internal/plugin"
)

type mapResolver map[string]EngineMetadata

func (m mapResolver) ResolveEngineConfig(name string) EngineMetadata {
	return m[name]
}

type testFixture struct {
	t          *testing.T
	base       string
	paths      Paths
	rootPath   string
	outPath    string
	enginePath string
	rootText   string
	outText    string
	engineText string
	svc        *Service
}

func testMkdir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, mode); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func testWrite(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir parent %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func testRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func quoteTOML(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func shortTempDir(t *testing.T, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", pattern)
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("chmod %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newTestFixture(t *testing.T) *testFixture {
	t.Helper()
	base := t.TempDir()
	testMkdir(t, base, 0o700)

	// The validated transports.unix.path is capped at 100 bytes. Long
	// subtest names under t.TempDir can push the fixture socket over that
	// limit, so use a short per-test directory under TMPDIR in that case.
	runtimeBase := filepath.Join(base, "run")
	if len(filepath.Join(runtimeBase, "t.sock")) > 100 {
		runtimeBase = shortTempDir(t, "vgr-")
	}

	paths := Paths{
		Home:        filepath.Join(base, "home"),
		ConfigHome:  filepath.Join(base, "config"),
		DataHome:    filepath.Join(base, "data"),
		StateHome:   filepath.Join(base, "state"),
		CacheHome:   filepath.Join(base, "cache"),
		RuntimeBase: runtimeBase,
	}
	for _, d := range []string{paths.Home, paths.ConfigHome, paths.DataHome, paths.StateHome, paths.CacheHome, paths.RuntimeBase} {
		testMkdir(t, d, 0o700)
	}
	t.Setenv("HOME", paths.Home)
	t.Setenv("XDG_CONFIG_HOME", paths.ConfigHome)
	t.Setenv("XDG_DATA_HOME", paths.DataHome)
	t.Setenv("XDG_STATE_HOME", paths.StateHome)
	t.Setenv("XDG_CACHE_HOME", paths.CacheHome)
	t.Setenv("XDG_RUNTIME_DIR", paths.RuntimeBase)

	confDir := paths.ConfigDir()
	testMkdir(t, confDir, 0o700)

	rootPath := filepath.Join(confDir, "voicego.toml")
	outPath := filepath.Join(confDir, "output-null.toml")
	enginePath := paths.EngineConfigPath("alpha")
	testMkdir(t, filepath.Dir(enginePath), 0o700)
	sock := filepath.Join(paths.RuntimeBase, "t.sock")

	rootText := "# voicego test config\n" +
		"[transports.unix]\n" +
		"enabled = true\n" +
		"path = " + quoteTOML(sock) + "\n" +
		"\n" +
		"[server]\n" +
		"# keep this comment\n" +
		"log_level = \"info\"\n" +
		"\n" +
		"[defaults]\n" +
		"engine = \"alpha\"\n" +
		"output_module = \"null\"\n" +
		"\n" +
		"[[include.output]]\n" +
		"path = " + quoteTOML(outPath) + "\n" +
		"\n" +
		"[[engines.engine]]\n" +
		"name = \"alpha\"\n" +
		"enabled = true\n" +
		"config = " + quoteTOML(enginePath) + "\n"
	outText := "# output endpoint\nname = \"null\"\nendpoint = \"null\"\n"
	engineText := "voice = \"en\"\n"

	testWrite(t, rootPath, []byte(rootText), 0o600)
	testWrite(t, outPath, []byte(outText), 0o600)
	testWrite(t, enginePath, []byte(engineText), 0o600)

	f := &testFixture{
		t:          t,
		base:       base,
		paths:      paths,
		rootPath:   rootPath,
		outPath:    outPath,
		enginePath: enginePath,
		rootText:   rootText,
		outText:    outText,
		engineText: engineText,
	}
	f.svc = f.newService()
	return f
}

func (f *testFixture) newService() *Service {
	f.t.Helper()
	svc, err := NewService(f.rootPath, f.paths)
	if err != nil {
		f.t.Fatalf("NewService: %v", err)
	}
	baseTime := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	var ticks atomic.Int64
	svc.Now = func() time.Time {
		n := ticks.Add(1)
		return baseTime.Add(time.Duration(n-1) * time.Millisecond)
	}
	svc.IDs = mapResolver{}
	return svc
}

func pluginSchema(fields ...enginehost.PluginConfigField) *enginehost.PluginConfigSchema {
	return &enginehost.PluginConfigSchema{Schema: 1, Fields: fields}
}

func (f *testFixture) setEngineResolvers(meta map[string]EngineMetadata) {
	f.svc.IDs = mapResolver(meta)
}

func (f *testFixture) plan(edits ...Edit) *ChangeSet {
	f.t.Helper()
	cs, err := f.svc.Plan(context.Background(), edits)
	if err != nil {
		f.t.Fatalf("Plan: %v", err)
	}
	return cs
}

func (f *testFixture) planErr(edits ...Edit) error {
	f.t.Helper()
	cs, err := f.svc.Plan(context.Background(), edits)
	if err == nil {
		f.t.Fatalf("Plan unexpectedly succeeded: %+v", cs)
	}
	return err
}

func (f *testFixture) apply(edits ...Edit) string {
	f.t.Helper()
	cs := f.plan(edits...)
	id, err := f.svc.Apply(context.Background(), cs, ApplyOptions{})
	if err != nil {
		f.t.Fatalf("Apply: %v (changes=%+v)", err, cs.Files)
	}
	return id
}

func (f *testFixture) applyOpts(cs *ChangeSet, opts ApplyOptions) (string, error) {
	f.t.Helper()
	return f.svc.Apply(context.Background(), cs, opts)
}

func (f *testFixture) resetFiles() {
	f.t.Helper()
	testWrite(f.t, f.rootPath, []byte(f.rootText), 0o600)
	testWrite(f.t, f.outPath, []byte(f.outText), 0o600)
	testWrite(f.t, f.enginePath, []byte(f.engineText), 0o600)
}

func wantExit(t *testing.T, err error, code int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected exit code %d, got nil", code)
	}
	if got := ExitCode(err); got != code {
		t.Fatalf("exit code = %d, want %d (err=%v)", got, code, err)
	}
}

func wantErrContains(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", substr)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("error %q does not contain %q", err.Error(), substr)
	}
}

func hasDiag(diags []Diagnostic, sev lint.Severity, substr string) bool {
	for _, d := range diags {
		if d.Severity == sev && strings.Contains(d.Message, substr) {
			return true
		}
	}
	return false
}

func wantDiag(t *testing.T, diags []Diagnostic, sev lint.Severity, substr string) {
	t.Helper()
	if !hasDiag(diags, sev, substr) {
		t.Fatalf("missing %s diagnostic containing %q in %+v", sev, substr, diags)
	}
}

func diagsHaveError(diags []Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == lint.SeverityError {
			return true
		}
	}
	return false
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	return fi.Mode().Perm()
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func findChange(cs *ChangeSet, resolved string) *FileChange {
	for i := range cs.Files {
		if filepath.Clean(cs.Files[i].ResolvedPath) == filepath.Clean(resolved) {
			return &cs.Files[i]
		}
	}
	return nil
}

func boolPtr(b bool) *bool { return &b }

func crashAt(step string) FailpointFunc {
	return func(cur string) error {
		if cur == step {
			return ErrSimulatedCrash
		}
		return nil
	}
}

func failAt(step string) FailpointFunc {
	return func(cur string) error {
		if cur == step {
			return errors.New("injected failpoint")
		}
		return nil
	}
}
