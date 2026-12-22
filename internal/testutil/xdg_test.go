package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewXDGIsolatesEnvAndCreatesPrivateDirs(t *testing.T) {
	keys := []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"}
	before := make(map[string]string, len(keys))
	for _, k := range keys {
		before[k] = os.Getenv(k)
	}

	var x *XDG
	t.Run("isolated", func(t *testing.T) {
		x = NewXDG(t)
		if x.Root == "" || !filepath.IsAbs(x.Root) {
			t.Fatalf("root = %q, want absolute path", x.Root)
		}
		home, _ := os.UserHomeDir()
		if home != "" && (x.Root == home || pathWithin(x.Root, home)) {
			t.Fatalf("XDG root %s is under HOME %s", x.Root, home)
		}
		for _, d := range []string{x.ConfigHome, x.DataHome, x.StateHome, x.CacheHome, x.RuntimeDir} {
			fi, err := os.Stat(d)
			if err != nil {
				t.Fatalf("stat %s: %v", d, err)
			}
			if !fi.IsDir() {
				t.Fatalf("%s is not a directory", d)
			}
			if fi.Mode().Perm() != 0o700 {
				t.Fatalf("%s mode = %o, want 700", d, fi.Mode().Perm())
			}
			if !pathWithin(d, x.Root) {
				t.Fatalf("%s is not under root %s", d, x.Root)
			}
		}

		want := map[string]string{
			"XDG_CONFIG_HOME": x.ConfigHome,
			"XDG_DATA_HOME":   x.DataHome,
			"XDG_STATE_HOME":  x.StateHome,
			"XDG_CACHE_HOME":  x.CacheHome,
			"XDG_RUNTIME_DIR": x.RuntimeDir,
		}
		for k, v := range want {
			if got := os.Getenv(k); got != v {
				t.Errorf("%s = %q, want %q", k, got, v)
			}
		}
		env := x.Env()
		if len(env) != 5 {
			t.Fatalf("Env() = %v, want 5 entries", env)
		}
		for _, kv := range env {
			key, val, ok := strings.Cut(kv, "=")
			if !ok || want[key] != val {
				t.Errorf("Env() entry %q does not match %v", kv, want[key])
			}
		}
		if got := x.ConfigPath("voicego", "voicego.toml"); got != filepath.Join(x.ConfigHome, "voicego", "voicego.toml") {
			t.Errorf("ConfigPath = %q", got)
		}
		if got := x.DataPath(); got != x.DataHome {
			t.Errorf("DataPath() = %q", got)
		}
		if got := x.StatePath("a"); got != filepath.Join(x.StateHome, "a") {
			t.Errorf("StatePath = %q", got)
		}
		if got := x.CachePath("b"); got != filepath.Join(x.CacheHome, "b") {
			t.Errorf("CachePath = %q", got)
		}
		if got := x.RuntimePath("voicegod.sock"); got != filepath.Join(x.RuntimeDir, "voicegod.sock") {
			t.Errorf("RuntimePath = %q", got)
		}
	})
	if x == nil {
		t.Fatal("subtest did not run")
	}
	for _, k := range keys {
		if got := os.Getenv(k); got != before[k] {
			t.Errorf("%s after cleanup = %q, want restored %q", k, got, before[k])
		}
	}
}

func TestNewXDGAtRemovesOwnedRoot(t *testing.T) {
	var root string
	t.Run("owned", func(t *testing.T) {
		root = filepath.Join(t.TempDir(), "case")
		x := NewXDGAt(t, root)
		if x.Root != root {
			t.Fatalf("Root = %q, want %q", x.Root, root)
		}
		if _, err := os.Stat(filepath.Join(root, "runtime")); err != nil {
			t.Fatalf("runtime dir missing: %v", err)
		}
	})
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("root %s still exists after test cleanup (err=%v)", root, err)
	}
}

func TestValidateRootRejectsProtectedPaths(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Fatalf("UserHomeDir: %q, %v", home, err)
	}
	cases := []struct {
		name string
		root string
	}{
		{"empty", ""},
		{"relative", "relative/xdg"},
		{"slash", "/"},
		{"home", home},
		{"home child", filepath.Join(home, "xdg-test-root")},
		{"home config", filepath.Join(home, ".config", "voicego", "xdg")},
		{"home cache", filepath.Join(home, ".cache", "voicego")},
		{"home ssh", filepath.Join(home, ".ssh", "voicego")},
		{"ancestor of home", filepath.Dir(home)},
		{"etc", "/etc/voicego-test"},
		{"usr", "/usr/local/share/voicego-test"},
		{"ancestor of etc", "/usr"},
		{"proc", "/proc/voicego"},
		{"production config", filepath.Join(home, ".config", "voicego", "voicego.toml")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := validateRoot(tc.root); err == nil {
				t.Fatalf("validateRoot(%q) = %q, nil; want error", tc.root, got)
			}
		})
	}
}

func TestValidateRootRejectsEnvXDGAndSymlinkBypass(t *testing.T) {
	base := t.TempDir()
	envDir := filepath.Join(base, "ambient-config")
	t.Setenv("XDG_CONFIG_HOME", envDir)
	if _, err := validateRoot(filepath.Join(envDir, "xdg")); err == nil {
		t.Fatalf("root under ambient XDG_CONFIG_HOME accepted")
	}
	if _, err := validateRoot(envDir); err == nil {
		t.Fatalf("ambient XDG_CONFIG_HOME itself accepted")
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Fatalf("UserHomeDir: %q, %v", home, err)
	}
	link := filepath.Join(base, "link-to-home")
	if err := os.Symlink(home, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := validateRoot(filepath.Join(link, "xdg")); err == nil {
		t.Fatal("root via symlink into HOME accepted; guard must resolve symlinks")
	}

	target := filepath.Join(base, "real")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	goodLink := filepath.Join(base, "link-to-temp")
	if err := os.Symlink(target, goodLink); err != nil {
		t.Fatalf("symlink temp: %v", err)
	}
	if got, err := validateRoot(filepath.Join(goodLink, "xdg")); err != nil || got != filepath.Join(goodLink, "xdg") {
		t.Fatalf("validateRoot(temp symlink) = %q, %v; want accepted clean path", got, err)
	}
}

func TestValidateRootAllowsDesignatedRoots(t *testing.T) {
	for _, root := range []string{
		filepath.Join(t.TempDir(), "xdg"),
		"/tmp/user/1000/voicego-test/case-xdg",
		"/run/user/1000/voicego-test-root",
	} {
		if got, err := validateRoot(root); err != nil || got != filepath.Clean(root) {
			t.Errorf("validateRoot(%q) = %q, %v; want accepted", root, got, err)
		}
	}
}

func TestProductionPathsStableSortedNoLiveLogs(t *testing.T) {
	paths := ProductionPaths()
	if len(paths) == 0 {
		t.Fatal("ProductionPaths returned nothing")
	}
	for i := 1; i < len(paths); i++ {
		if paths[i-1] >= paths[i] {
			t.Fatalf("ProductionPaths not strictly sorted/deduped at %d: %q >= %q", i, paths[i-1], paths[i])
		}
	}
	for _, p := range paths {
		lower := strings.ToLower(p)
		if strings.HasSuffix(lower, ".log") ||
			strings.Contains(lower, "/state/") ||
			strings.Contains(lower, "/runtime/") ||
			strings.Contains(lower, "/cache/") {
			t.Errorf("ProductionPaths includes live/writable path %q", p)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		want := filepath.Join(home, ".config", "voicego", "voicego.toml")
		found := false
		for _, p := range paths {
			if p == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("ProductionPaths missing %q", want)
		}
	}
}

func TestShortRuntimeBaseLifecycle(t *testing.T) {
	var dir string
	t.Run("short", func(t *testing.T) {
		dir = ShortRuntimeBase(t)
		if !filepath.IsAbs(dir) {
			t.Fatalf("ShortRuntimeBase = %q, want absolute", dir)
		}
		if len(dir) > 40 {
			t.Fatalf("ShortRuntimeBase = %q is too long for AF_UNIX sockets", dir)
		}
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			t.Fatalf("stat %s: %v (fi=%v)", dir, err, fi)
		}
	})
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("short runtime %s still exists after cleanup (err=%v)", dir, err)
	}
}

func TestCanaryDetectsChanges(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "voicego.toml")
	if err := os.WriteFile(file, []byte("one\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	dir := filepath.Join(base, "engines")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	absent := filepath.Join(base, "missing")

	c := newCanary([]string{file, dir, absent})
	if changes := c.diff(); len(changes) != 0 {
		t.Fatalf("fresh canary reported changes: %v", changes)
	}

	// Modify file contents/size.
	if err := os.WriteFile(file, []byte("two-two\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	// Create a child in the snapshotted directory.
	child := filepath.Join(dir, "voicego-engine-x")
	if err := os.WriteFile(child, []byte("binary"), 0o755); err != nil {
		t.Fatalf("write child: %v", err)
	}
	// Create the previously absent path.
	if err := os.WriteFile(absent, []byte("new"), 0o600); err != nil {
		t.Fatalf("write absent: %v", err)
	}
	changes := strings.Join(c.diff(), "\n")
	for _, want := range []string{"modified " + file, "created " + child, "created " + absent} {
		if !strings.Contains(changes, want) {
			t.Errorf("canary diff missing %q:\n%s", want, changes)
		}
	}

	// Snapshot the existing file and directory, then remove them.
	c2 := newCanary([]string{file, dir})
	if err := os.Remove(file); err != nil {
		t.Fatalf("remove file: %v", err)
	}
	if err := os.Remove(child); err != nil {
		t.Fatalf("remove child: %v", err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatalf("remove dir: %v", err)
	}
	changes = strings.Join(c2.diff(), "\n")
	for _, want := range []string{"removed " + file, "removed " + child, "removed " + dir} {
		if !strings.Contains(changes, want) {
			t.Errorf("canary diff missing %q:\n%s", want, changes)
		}
	}
}

func TestCanaryDetectsSymlinkRetarget(t *testing.T) {
	base := t.TempDir()
	targetA := filepath.Join(base, "a")
	targetB := filepath.Join(base, "b")
	if err := os.WriteFile(targetA, []byte("a"), 0o600); err != nil {
		t.Fatalf("write a: %v", err)
	}
	if err := os.WriteFile(targetB, []byte("b"), 0o600); err != nil {
		t.Fatalf("write b: %v", err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(targetA, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	c := newCanary([]string{link})
	if err := os.Remove(link); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if err := os.Symlink(targetB, link); err != nil {
		t.Fatalf("resymlink: %v", err)
	}
	changes := strings.Join(c.diff(), "\n")
	if want := fmt.Sprintf("link %q->%q", targetA, targetB); !strings.Contains(changes, "modified "+link) || !strings.Contains(changes, want) {
		t.Fatalf("symlink retarget not reported (want %q):\n%s", want, changes)
	}
}

func TestCanaryMtimeChangeDetected(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("same"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	c := newCanary([]string{file})
	future := time.Now().Add(2 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(file, future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if diff := c.diff(); len(diff) == 0 {
		t.Fatal("canary did not detect mtime-only change")
	}
}
