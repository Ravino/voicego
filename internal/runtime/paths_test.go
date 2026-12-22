package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolvePathsFromEnv(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	p, err := ResolvePathsFromEnv(envMap(map[string]string{"HOME": home}))
	if err != nil {
		t.Fatalf("ResolvePathsFromEnv defaults: %v", err)
	}
	if p.Home != home ||
		p.ConfigHome != filepath.Join(home, ".config") ||
		p.DataHome != filepath.Join(home, ".local", "share") ||
		p.StateHome != filepath.Join(home, ".local", "state") ||
		p.CacheHome != filepath.Join(home, ".cache") ||
		p.RuntimeBase != "" {
		t.Fatalf("defaults = %+v", p)
	}
	if got := p.RuntimeDir(); got != filepath.Join(home, ".local", "state", "voicego", "run") {
		t.Fatalf("fallback RuntimeDir = %q", got)
	}
	if got := p.RuntimeFile(); got != filepath.Join(home, ".local", "state", "voicego", "run", "runtime.json") {
		t.Fatalf("fallback RuntimeFile = %q", got)
	}

	p, err = ResolvePathsFromEnv(envMap(map[string]string{
		"HOME":            "  " + home + "/  ",
		"XDG_CONFIG_HOME": base + "/cfg/",
		"XDG_DATA_HOME":   base + "/data",
		"XDG_STATE_HOME":  base + "/state",
		"XDG_CACHE_HOME":  base + "/cache",
		"XDG_RUNTIME_DIR": base + "/run/",
	}))
	if err != nil {
		t.Fatalf("ResolvePathsFromEnv overrides: %v", err)
	}
	if p.Home != home || p.ConfigHome != base+"/cfg" || p.DataHome != base+"/data" ||
		p.StateHome != base+"/state" || p.CacheHome != base+"/cache" || p.RuntimeBase != base+"/run" {
		t.Fatalf("overrides = %+v", p)
	}
	if got := p.RuntimeDir(); got != base+"/run/voicego" {
		t.Fatalf("RuntimeDir = %q", got)
	}
	if got := p.RuntimeFile(); got != base+"/run/voicego/runtime.json" {
		t.Fatalf("RuntimeFile = %q", got)
	}

	// Relative and root values are ignored in favour of HOME fallbacks.
	p, err = ResolvePathsFromEnv(envMap(map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": "relative/cfg",
		"XDG_DATA_HOME":   "/",
		"XDG_STATE_HOME":  "relative/state",
		"XDG_CACHE_HOME":  "/",
		"XDG_RUNTIME_DIR": "relative/run",
	}))
	if err != nil {
		t.Fatalf("ResolvePathsFromEnv ignored relative: %v", err)
	}
	if p.ConfigHome != filepath.Join(home, ".config") ||
		p.DataHome != filepath.Join(home, ".local", "share") ||
		p.StateHome != filepath.Join(home, ".local", "state") ||
		p.CacheHome != filepath.Join(home, ".cache") ||
		p.RuntimeBase != "" {
		t.Fatalf("relative/root XDG not ignored: %+v", p)
	}

	for _, badHome := range []string{"", "/", "relative/home"} {
		if _, err := ResolvePathsFromEnv(envMap(map[string]string{"HOME": badHome})); err == nil {
			t.Errorf("ResolvePathsFromEnv HOME=%q succeeded", badHome)
		}
	}
	if _, err := ResolvePathsFromEnv(envMap(map[string]string{})); err == nil {
		t.Errorf("ResolvePathsFromEnv empty env succeeded")
	}
}

func TestEnsureRuntimeDir(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "a", "b", "voicego")
	if err := EnsureRuntimeDir(dir); err != nil {
		t.Fatalf("EnsureRuntimeDir create: %v", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("created dir mode = %v, want 0700", fi.Mode())
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := EnsureRuntimeDir(dir); err != nil {
		t.Fatalf("EnsureRuntimeDir tighten: %v", err)
	}
	fi, _ = os.Lstat(dir)
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("tightened mode = %v, want 0700", fi.Mode())
	}

	if err := EnsureRuntimeDir(""); err == nil {
		t.Fatalf("EnsureRuntimeDir empty succeeded")
	}
	filePath := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := EnsureRuntimeDir(filePath); err == nil {
		t.Fatalf("EnsureRuntimeDir regular file succeeded")
	}
	realDir := filepath.Join(base, "real-dir")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("mkdir real: %v", err)
	}
	link := filepath.Join(base, "link-dir")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := EnsureRuntimeDir(link); err == nil {
		t.Fatalf("EnsureRuntimeDir symlink succeeded")
	}
	if os.Geteuid() == 0 {
		foreign := filepath.Join(base, "foreign")
		if err := os.Mkdir(foreign, 0o700); err != nil {
			t.Fatalf("mkdir foreign: %v", err)
		}
		if err := os.Chown(foreign, 65534, 65534); err != nil {
			t.Fatalf("chown foreign: %v", err)
		}
		if err := EnsureRuntimeDir(foreign); err == nil {
			t.Fatalf("EnsureRuntimeDir foreign-owned succeeded")
		}
	}
}

func TestResolveRuntimeDirFromEnv(t *testing.T) {
	base := t.TempDir()
	rtBase := filepath.Join(base, "xdg-runtime")
	stateBase := filepath.Join(base, "xdg-state")
	home := filepath.Join(base, "home")

	// XDG_RUNTIME_DIR preferred.
	got, err := ResolveRuntimeDirFromEnv(envMap(map[string]string{
		"XDG_RUNTIME_DIR": rtBase,
		"XDG_STATE_HOME":  stateBase,
		"HOME":            home,
	}))
	if err != nil {
		t.Fatalf("ResolveRuntimeDirFromEnv runtime: %v", err)
	}
	want := filepath.Join(rtBase, "voicego")
	if got != want {
		t.Fatalf("runtime dir = %q, want %q", got, want)
	}
	fi, err := os.Lstat(want)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("runtime dir stat = %v, %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(stateBase, "voicego", "run")); !os.IsNotExist(err) {
		t.Fatalf("state fallback created despite usable runtime dir: %v", err)
	}

	// Unset XDG_RUNTIME_DIR falls back to XDG_STATE_HOME/voicego/run.
	if err := os.Remove(want); err != nil {
		t.Fatalf("remove first runtime dir: %v", err)
	}
	got, err = ResolveRuntimeDirFromEnv(envMap(map[string]string{
		"XDG_STATE_HOME": stateBase,
		"HOME":           home,
	}))
	if err != nil {
		t.Fatalf("ResolveRuntimeDirFromEnv state: %v", err)
	}
	want = filepath.Join(stateBase, "voicego", "run")
	if got != want {
		t.Fatalf("state dir = %q, want %q", got, want)
	}
	fi, err = os.Lstat(want)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("state dir stat = %v, %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(rtBase, "voicego")); !os.IsNotExist(err) {
		t.Fatalf("runtime dir created despite unset XDG_RUNTIME_DIR: %v", err)
	}

	// Relative XDG_STATE_HOME falls back to HOME/.local/state.
	got, err = ResolveRuntimeDirFromEnv(envMap(map[string]string{
		"HOME":            home,
		"XDG_STATE_HOME":  "relative/state",
		"XDG_RUNTIME_DIR": "relative/rt",
	}))
	if err != nil {
		t.Fatalf("ResolveRuntimeDirFromEnv HOME fallback: %v", err)
	}
	if want := filepath.Join(home, ".local", "state", "voicego", "run"); got != want {
		t.Fatalf("HOME fallback dir = %q, want %q", got, want)
	}

	// Unusable XDG_RUNTIME_DIR (here a regular file at <base>/voicego) falls
	// back to state.
	badRuntime := filepath.Join(base, "bad-rt")
	if err := os.MkdirAll(badRuntime, 0o700); err != nil {
		t.Fatalf("mkdir bad runtime: %v", err)
	}
	if err := os.WriteFile(filepath.Join(badRuntime, "voicego"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write bad runtime file: %v", err)
	}
	fallbackState := filepath.Join(base, "fallback-state")
	got, err = ResolveRuntimeDirFromEnv(envMap(map[string]string{
		"XDG_RUNTIME_DIR": badRuntime,
		"XDG_STATE_HOME":  fallbackState,
		"HOME":            home,
	}))
	if err != nil {
		t.Fatalf("ResolveRuntimeDirFromEnv unusable runtime fallback: %v", err)
	}
	if want := filepath.Join(fallbackState, "voicego", "run"); got != want {
		t.Fatalf("unusable runtime fallback = %q, want %q", got, want)
	}

	// A symlinked runtime dir is rejected and falls back too.
	symBase := filepath.Join(base, "sym-base")
	if err := os.MkdirAll(filepath.Join(symBase, "real"), 0o700); err != nil {
		t.Fatalf("mkdir sym real: %v", err)
	}
	if err := os.Symlink(filepath.Join(symBase, "real"), filepath.Join(symBase, "voicego")); err != nil {
		t.Fatalf("symlink runtime dir: %v", err)
	}
	symState := filepath.Join(base, "sym-state")
	got, err = ResolveRuntimeDirFromEnv(envMap(map[string]string{
		"XDG_RUNTIME_DIR": symBase,
		"XDG_STATE_HOME":  symState,
	}))
	if err != nil {
		t.Fatalf("ResolveRuntimeDirFromEnv symlink fallback: %v", err)
	}
	if want := filepath.Join(symState, "voicego", "run"); got != want {
		t.Fatalf("symlink fallback = %q, want %q", got, want)
	}

	// No usable root and no HOME is an error.
	if _, err := ResolveRuntimeDirFromEnv(envMap(map[string]string{
		"XDG_RUNTIME_DIR": badRuntime,
	})); err == nil || !strings.Contains(err.Error(), "HOME") {
		t.Fatalf("no HOME error = %v", err)
	}
	if _, err := ResolveRuntimeDirFromEnv(envMap(map[string]string{})); err == nil {
		t.Fatalf("empty env succeeded")
	}

	// Both runtime and state candidates unusable: joined diagnostic. The state
	// candidate path is occupied by a regular file, so it cannot be a directory.
	badState := filepath.Join(base, "bad-state")
	if err := os.MkdirAll(filepath.Join(badState, "voicego"), 0o700); err != nil {
		t.Fatalf("mkdir bad state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(badState, "voicego", "run"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write bad state run: %v", err)
	}
	if _, err := ResolveRuntimeDirFromEnv(envMap(map[string]string{
		"XDG_RUNTIME_DIR": badRuntime,
		"XDG_STATE_HOME":  badState,
	})); err == nil || !strings.Contains(err.Error(), "no usable runtime dir") {
		t.Fatalf("both unusable error = %v", err)
	}
}

func TestRuntimeDirFallbackAndUID(t *testing.T) {
	p := Paths{RuntimeBase: "/run/user/1000", StateHome: "/state"}
	if got := p.RuntimeDir(); got != "/run/user/1000/voicego" {
		t.Fatalf("RuntimeDir = %q", got)
	}
	if got := RuntimeFilePath("/run/user/1000/voicego"); got != "/run/user/1000/voicego/runtime.json" {
		t.Fatalf("RuntimeFilePath = %q", got)
	}
	if got := (Paths{}).RuntimeDir(); got != "" {
		t.Fatalf("empty Paths RuntimeDir = %q", got)
	}
	if got := (Paths{}).RuntimeFile(); got != "" {
		t.Fatalf("empty Paths RuntimeFile = %q", got)
	}
	dir := filepath.Join(t.TempDir(), "owned")
	if err := EnsureRuntimeDir(dir); err != nil {
		t.Fatalf("EnsureRuntimeDir: %v", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		t.Fatalf("dir owner = %+v, want euid %d", st, os.Geteuid())
	}
}
