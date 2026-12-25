// Package testutil holds reusable, hermetic test-harness helpers for voicego
// (ADR-0017 §11): isolated XDG/runtime roots with production-path guards,
// build-once helpers for the fake engine fixture, and canary checks proving a
// test never wrote outside its isolated roots.
//
// Nothing in this package (or its fakeengine subpackage) is linked into release
// binaries; it exists for tests and test daemons only.
package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// XDG is an isolated XDG base-directory layout. Every field is an absolute
// path owned by the test; none of them is $HOME or a production directory.
type XDG struct {
	Root       string
	ConfigHome string
	DataHome   string
	StateHome  string
	CacheHome  string
	RuntimeDir string
}

// NewXDG creates a fresh isolated XDG layout under t.TempDir(), sets
// XDG_CONFIG_HOME, XDG_DATA_HOME, XDG_STATE_HOME, XDG_CACHE_HOME and
// XDG_RUNTIME_DIR with t.Setenv (restored automatically), and installs a canary
// check that fails the test if any stable production/user config path was
// modified during the test.
//
// Use NewXDGAt instead when a short, explicit root is needed for AF_UNIX
// path-length limits (for example under the project temp root).
func NewXDG(t testing.TB) *XDG {
	t.Helper()
	return NewXDGAt(t, filepath.Join(t.TempDir(), "xdg"))
}

// NewXDGAt creates a fresh isolated XDG layout rooted at root. root must be an
// absolute, clean path that does not exist yet and is not a protected
// production or user configuration location (see ProductionPaths and the
// built-in HOME/XDG guards). The root and the five base directories are created
// mode 0700 and removed on test cleanup.
func NewXDGAt(t testing.TB, root string) *XDG {
	t.Helper()
	root, err := validateRoot(root)
	if err != nil {
		t.Fatalf("testutil.NewXDGAt: %v", err)
	}
	snap := newCanary(ProductionPaths())
	// Re-check after guard computed canonical root; validateRoot canonicalises
	// only for comparison, the actual created path is the cleaned caller path.
	if fi, statErr := os.Lstat(root); statErr == nil {
		t.Fatalf("testutil.NewXDGAt: root %s already exists (mode %s); use a fresh path", root, fi.Mode())
	} else if !os.IsNotExist(statErr) {
		t.Fatalf("testutil.NewXDGAt: stat root %s: %v", root, statErr)
	}
	dirs := []string{
		filepath.Join(root, "config"),
		filepath.Join(root, "data"),
		filepath.Join(root, "state"),
		filepath.Join(root, "cache"),
		filepath.Join(root, "runtime"),
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("create XDG root %s: %v", root, err)
	}
	chmodPrivateDir(t, root)
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("create XDG dir %s: %v", d, err)
		}
		chmodPrivateDir(t, d)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	x := &XDG{
		Root:       root,
		ConfigHome: dirs[0],
		DataHome:   dirs[1],
		StateHome:  dirs[2],
		CacheHome:  dirs[3],
		RuntimeDir: dirs[4],
	}
	x.SetEnv(t)
	t.Cleanup(func() { checkCanary(t, snap) })
	return x
}

func chmodPrivateDir(t testing.TB, dir string) {
	t.Helper()
	// Explicit chmod so a permissive umask cannot widen the dir and a restrictive
	// one cannot leave it unreadable by the test user.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod %s: %v", dir, err)
	}
}

// Env returns the five XDG assignments ("KEY=value") for an exec.Cmd.Env.
func (x *XDG) Env() []string {
	return []string{
		"XDG_CONFIG_HOME=" + x.ConfigHome,
		"XDG_DATA_HOME=" + x.DataHome,
		"XDG_STATE_HOME=" + x.StateHome,
		"XDG_CACHE_HOME=" + x.CacheHome,
		"XDG_RUNTIME_DIR=" + x.RuntimeDir,
	}
}

// SetEnv applies the layout to the current test process via t.Setenv. NewXDG
// and NewXDGAt call it automatically; call it explicitly only when re-applying
// the layout inside a test after an env override.
func (x *XDG) SetEnv(t testing.TB) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", x.ConfigHome)
	t.Setenv("XDG_DATA_HOME", x.DataHome)
	t.Setenv("XDG_STATE_HOME", x.StateHome)
	t.Setenv("XDG_CACHE_HOME", x.CacheHome)
	t.Setenv("XDG_RUNTIME_DIR", x.RuntimeDir)
}

// ConfigPath joins elem under XDG_CONFIG_HOME.
func (x *XDG) ConfigPath(elem ...string) string { return join(x.ConfigHome, elem) }

// DataPath joins elem under XDG_DATA_HOME.
func (x *XDG) DataPath(elem ...string) string { return join(x.DataHome, elem) }

// StatePath joins elem under XDG_STATE_HOME.
func (x *XDG) StatePath(elem ...string) string { return join(x.StateHome, elem) }

// CachePath joins elem under XDG_CACHE_HOME.
func (x *XDG) CachePath(elem ...string) string { return join(x.CacheHome, elem) }

// RuntimePath joins elem under XDG_RUNTIME_DIR.
func (x *XDG) RuntimePath(elem ...string) string { return join(x.RuntimeDir, elem) }

func join(base string, elem []string) string {
	if len(elem) == 0 {
		return base
	}
	parts := append([]string{base}, elem...)
	return filepath.Join(parts...)
}

// ShortRuntimeBase returns a fresh short directory for engine-host runtime
// sockets (AF_UNIX paths are limited to ~108 bytes on Linux). It is created
// with os.MkdirTemp under the project scratch root (TmpRoot: make test points
// TMPDIR at a short hermetic run dir) and removed on test cleanup. Callers
// pass it as enginehost.Config's RuntimeBase.
func ShortRuntimeBase(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp(TmpRoot(t), "vg-rt-")
	if err != nil {
		t.Fatalf("create short runtime base: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// ProductionPaths returns the stable production/user configuration and binary
// paths that tests must never modify. The canary snapshots these (metadata
// only; never contents); writable live paths such as logs, state and runtime
// files are deliberately excluded so a concurrently running production daemon
// cannot make the canary flaky.
func ProductionPaths() []string {
	var paths []string
	if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
		paths = append(paths,
			filepath.Join(home, ".config", "voicego", "voicego.toml"),
			filepath.Join(home, ".config", "voicego", "engines"),
			filepath.Join(home, ".local", "share", "voicego", "plugins"),
			filepath.Join(home, ".local", "bin", "voicegod"),
			filepath.Join(home, ".local", "libexec", "voicego"),
		)
	}
	paths = append(paths,
		"/etc/voicego",
		"/usr/local/bin/voicegod",
		"/usr/bin/voicegod",
		"/usr/local/libexec/voicego",
		"/usr/libexec/voicego",
		"/usr/local/share/voicego",
		"/usr/share/voicego",
	)
	for _, env := range []struct {
		key string
		rel []string
	}{
		{"XDG_CONFIG_HOME", []string{"voicego", "voicego.toml"}},
		{"XDG_DATA_HOME", []string{"voicego", "plugins"}},
	} {
		base := strings.TrimSpace(os.Getenv(env.key))
		if base == "" || !filepath.IsAbs(base) || filepath.Clean(base) == "/" {
			continue
		}
		paths = append(paths, filepath.Join(append([]string{base}, env.rel...)...))
	}
	// Deduplicate and sort for deterministic snapshots.
	seen := make(map[string]struct{}, len(paths))
	out := paths[:0]
	for _, p := range paths {
		p = filepath.Clean(p)
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sortStrings(out)
	return out
}

func validateRoot(root string) (string, error) {
	clean := strings.TrimSpace(root)
	if clean == "" {
		return "", fmt.Errorf("root is empty")
	}
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("root %q must be absolute", root)
	}
	clean = filepath.Clean(clean)
	if clean == "/" {
		return "", fmt.Errorf("root must not be /")
	}
	canon := canonicalPath(clean)

	var forbidden []string
	add := func(p string) {
		if p == "" || !filepath.IsAbs(p) {
			return
		}
		p = filepath.Clean(p)
		forbidden = append(forbidden, p, canonicalPath(p))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
		add(home)
		for _, rel := range [][]string{
			{".config"}, {".local"}, {".local", "share"}, {".local", "state"},
			{".local", "bin"}, {".local", "libexec"}, {".local", "share", "voicego"},
			{".config", "voicego"}, {".cache"}, {".ssh"}, {".gnupg"},
		} {
			add(filepath.Join(append([]string{home}, rel...)...))
		}
	}
	for _, envKey := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		add(os.Getenv(envKey))
	}
	for _, p := range []string{
		"/etc", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/boot", "/proc", "/sys", "/dev",
		"/var/lib/voicego", "/run/voicego", "/run/user/0",
	} {
		add(p)
	}
	for _, p := range ProductionPaths() {
		add(p)
	}

	for _, candidate := range []string{clean, canon} {
		for _, f := range forbidden {
			if candidate == f || pathWithin(candidate, f) {
				return "", fmt.Errorf("root %q resolves to protected path %q (HOME/production/XDG guard)", root, f)
			}
			// Also reject roots that are ancestors of a protected path (for
			// example /home or /usr/local), which would allow writes into the
			// protected tree.
			if pathWithin(f, candidate) {
				return "", fmt.Errorf("root %q is an ancestor of protected path %q (HOME/production/XDG guard)", root, f)
			}
		}
	}
	return clean, nil
}

// pathWithin reports whether child is equal to or lexically inside parent.
func pathWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// canonicalPath resolves symlinks on the deepest existing ancestor of p and
// re-appends the remaining components, so guards cannot be bypassed by a
// symlinked parent directory.
func canonicalPath(p string) string {
	p = filepath.Clean(p)
	cur := p
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

func sortStrings(s []string) {
	// Insertion sort keeps this file dependency-free for the tiny path lists.
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
