package enginehost

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestDiscoverResolvedPathAndExecPath: discovery records both the entry path
// (for diagnostics/provenance) and the canonical resolved path, and the
// spawn path helper prefers the pinned resolved path (ADR-0017 §2.1/§7.4).
func TestDiscoverResolvedPathAndExecPath(t *testing.T) {
	t.Parallel()
	targetDir := safeDir(t)
	target := writeExec(t, targetDir, "real-binary", 0o755)
	wantResolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	pluginDir := safeDir(t)
	link := filepath.Join(pluginDir, "voicego-engine-linked")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	flat := writeExec(t, pluginDir, "voicego-engine-flat", 0o755)

	rep, err := DiscoverWithReport(pluginDir, nil)
	if err != nil {
		t.Fatalf("DiscoverWithReport: %v", err)
	}
	linked, ok := rep.Engines["linked"]
	if !ok {
		t.Fatalf("symlinked engine missing: %v", rep.Engines)
	}
	if linked.Path != link {
		t.Errorf("linked.Path = %q, want entry path %q", linked.Path, link)
	}
	if linked.ResolvedPath != wantResolved {
		t.Errorf("linked.ResolvedPath = %q, want %q", linked.ResolvedPath, wantResolved)
	}
	if linked.Dir != pluginDir {
		t.Errorf("linked.Dir = %q, want %q", linked.Dir, pluginDir)
	}
	if got := linked.ExecPath(); got != wantResolved {
		t.Errorf("linked.ExecPath() = %q, want resolved %q", got, wantResolved)
	}

	flatD, ok := rep.Engines["flat"]
	if !ok {
		t.Fatalf("flat engine missing: %v", rep.Engines)
	}
	wantFlat, _ := filepath.EvalSymlinks(flat)
	if flatD.Path != flat || flatD.ResolvedPath != wantFlat {
		t.Errorf("flat engine = %+v, want Path=%q ResolvedPath=%q", flatD, flat, wantFlat)
	}
	if got := flatD.ExecPath(); got != wantFlat {
		t.Errorf("flat.ExecPath() = %q, want %q", got, wantFlat)
	}

	// Synthetic Discovered values without ResolvedPath keep the legacy fallback.
	if got := (Discovered{Path: "/legacy/path"}).ExecPath(); got != "/legacy/path" {
		t.Errorf("fallback ExecPath() = %q, want /legacy/path", got)
	}
}

// TestDiscoverActivationBundleLayout: the plugin manager's versioned layout
// (plugins/<name>/<version>/voicego-engine-<name> + activation symlink in the
// plugins dir) is discovered, with Path = activation symlink and ResolvedPath =
// immutable bundle binary, alongside flat legacy binaries in the same dir.
func TestDiscoverActivationBundleLayout(t *testing.T) {
	t.Parallel()
	dataHome := safeDir(t)
	plugins := filepath.Join(dataHome, "voicego", "plugins")
	if err := os.MkdirAll(plugins, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dataHome, "voicego"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(plugins, 0o755); err != nil {
		t.Fatal(err)
	}
	versionDir := filepath.Join(plugins, "rhvoice", "0.4.0")
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Join(plugins, "rhvoice"), versionDir} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	binary := writeExec(t, versionDir, "voicego-engine-rhvoice", 0o755)
	activation := filepath.Join(plugins, "voicego-engine-rhvoice")
	if err := os.Symlink(filepath.Join("rhvoice", "0.4.0", "voicego-engine-rhvoice"), activation); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	// Current installs keep flat binaries directly in the plugins dir.
	flat := writeExec(t, plugins, "voicego-engine-piper", 0o755)

	rep, err := DiscoverWithReport(plugins, nil)
	if err != nil {
		t.Fatalf("DiscoverWithReport: %v", err)
	}
	rv, ok := rep.Engines["rhvoice"]
	if !ok {
		t.Fatalf("rhvoice bundle not discovered: %v", rep.Engines)
	}
	wantResolved, _ := filepath.EvalSymlinks(binary)
	if rv.Path != activation || rv.ResolvedPath != wantResolved || rv.Dir != plugins {
		t.Errorf("rhvoice = %+v, want Path=%q ResolvedPath=%q Dir=%q",
			rv, activation, wantResolved, plugins)
	}
	if rv.ExecPath() != wantResolved {
		t.Errorf("rhvoice ExecPath() = %q, want %q", rv.ExecPath(), wantResolved)
	}
	piper, ok := rep.Engines["piper"]
	if !ok {
		t.Fatalf("flat piper not discovered: %v", rep.Engines)
	}
	wantFlat, _ := filepath.EvalSymlinks(flat)
	if piper.Path != flat || piper.ResolvedPath != wantFlat {
		t.Errorf("piper = %+v, want Path=%q ResolvedPath=%q", piper, flat, wantFlat)
	}
}

// TestDiscoverEntryParentPermissionCheck: the parent directory of the entry
// path is checked even when the resolved binary's parent is safe (and vice
// versa), closing both sides of the activation-symlink hardening gap.
func TestDiscoverEntryParentPermissionCheck(t *testing.T) {
	t.Parallel()
	t.Run("writable entry parent with safe target", func(t *testing.T) {
		t.Parallel()
		targetDir := safeDir(t)
		target := writeExec(t, targetDir, "target", 0o755)
		entryDir := t.TempDir()
		if err := os.Chmod(entryDir, 0o775); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(entryDir, "voicego-engine-entry")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		rep, err := DiscoverWithReport(entryDir, nil)
		if err != nil {
			t.Fatalf("DiscoverWithReport: %v", err)
		}
		if _, ok := rep.Engines["entry"]; ok {
			t.Fatal("binary under group-writable entry parent was discovered")
		}
		if len(rep.PermissionErrors) != 1 {
			t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
		}
		issue := rep.PermissionErrors[0]
		if issue.Path != entryDir || issue.Mode.Perm() != 0o775 {
			t.Errorf("issue = %+v, want path %s mode 0775", issue, entryDir)
		}
		if !strings.Contains(issue.Detail, "group/world writable") {
			t.Errorf("detail = %q, want group/world writable", issue.Detail)
		}
	})

	t.Run("writable resolved parent with safe entry parent", func(t *testing.T) {
		t.Parallel()
		entryDir := safeDir(t)
		bundleDir := safeDir(t)
		versionDir := filepath.Join(bundleDir, "rhvoice", "1.0.0")
		if err := os.MkdirAll(versionDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(bundleDir, "rhvoice"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(versionDir, 0o775); err != nil {
			t.Fatal(err)
		}
		binary := writeExec(t, versionDir, "voicego-engine-rhvoice", 0o755)
		if err := os.Symlink(binary, filepath.Join(entryDir, "voicego-engine-rhvoice")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		rep, err := DiscoverWithReport(entryDir, nil)
		if err != nil {
			t.Fatalf("DiscoverWithReport: %v", err)
		}
		if _, ok := rep.Engines["rhvoice"]; ok {
			t.Fatal("binary whose resolved parent is group-writable was discovered")
		}
		if len(rep.PermissionErrors) != 1 {
			t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
		}
		issue := rep.PermissionErrors[0]
		if issue.Path != versionDir || issue.Mode.Perm() != 0o775 {
			t.Errorf("issue = %+v, want path %s mode 0775", issue, versionDir)
		}
		if !strings.Contains(issue.Detail, "resolved parent directory") ||
			!strings.Contains(issue.Detail, "group/world writable") {
			t.Errorf("detail = %q, want resolved parent directory + group/world writable", issue.Detail)
		}
	})
}

// TestDiscoverSymlinkedSearchDirChecksResolvedDir: a search dir that is itself
// a symlink is allowed when its resolved directory is safe, and rejected when
// the resolved directory carries group/world write bits.
func TestDiscoverSymlinkedSearchDirChecksResolvedDir(t *testing.T) {
	t.Parallel()
	t.Run("safe resolved dir accepted", func(t *testing.T) {
		t.Parallel()
		realDir := safeDir(t)
		writeExec(t, realDir, "voicego-engine-real", 0o755)
		linkParent := safeDir(t)
		linkDir := filepath.Join(linkParent, "plugins")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		rep, err := DiscoverWithReport(linkDir, nil)
		if err != nil {
			t.Fatalf("DiscoverWithReport: %v", err)
		}
		d, ok := rep.Engines["real"]
		if !ok {
			t.Fatalf("engine in symlinked search dir not discovered: %v", rep.Engines)
		}
		if d.Path != filepath.Join(linkDir, "voicego-engine-real") {
			t.Errorf("Path = %q, want entry under symlinked dir", d.Path)
		}
		wantResolved, _ := filepath.EvalSymlinks(filepath.Join(realDir, "voicego-engine-real"))
		if d.ResolvedPath != wantResolved {
			t.Errorf("ResolvedPath = %q, want %q", d.ResolvedPath, wantResolved)
		}
	})
	t.Run("writable resolved dir rejected", func(t *testing.T) {
		t.Parallel()
		realDir := t.TempDir()
		if err := os.Chmod(realDir, 0o775); err != nil {
			t.Fatal(err)
		}
		writeExec(t, realDir, "voicego-engine-real", 0o755)
		linkParent := safeDir(t)
		linkDir := filepath.Join(linkParent, "plugins")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		rep, err := DiscoverWithReport(linkDir, nil)
		if err != nil {
			t.Fatalf("DiscoverWithReport: %v", err)
		}
		if len(rep.Engines) != 0 || len(rep.PermissionErrors) != 1 {
			t.Fatalf("engines=%v issues=%+v, want rejected", rep.Engines, rep.PermissionErrors)
		}
		resolvedReal, _ := filepath.EvalSymlinks(realDir)
		if rep.PermissionErrors[0].Path != resolvedReal {
			t.Errorf("issue path = %q, want resolved dir %q", rep.PermissionErrors[0].Path, resolvedReal)
		}
	})
}

// TestClientConfigForUsesPinnedResolvedPath: the default go-plugin command
// uses Discovered.ResolvedPath, never the mutable entry path.
func TestClientConfigForUsesPinnedResolvedPath(t *testing.T) {
	t.Parallel()
	cfg := Config{Logger: slog.New(slog.DiscardHandler)}.withDefaults()
	d := Discovered{
		Name:         "x",
		Path:         "/plugins/voicego-engine-x",
		ResolvedPath: "/plugins/x/1.0.0/voicego-engine-x",
	}
	plan := cfg.clientConfigFor(d, "", nil, nil, "", nil, nil)
	if got, want := plan.cmd.Path, d.ResolvedPath; got != want {
		t.Errorf("spawn cmd.Path = %q, want pinned resolved path %q", got, want)
	}

	// Legacy/synthetic Discovered without ResolvedPath still works.
	legacy := Discovered{Name: "x", Path: "/legacy/voicego-engine-x"}
	plan = cfg.clientConfigFor(legacy, "", nil, nil, "", nil, nil)
	if got, want := plan.cmd.Path, legacy.Path; got != want {
		t.Errorf("legacy spawn cmd.Path = %q, want %q", got, want)
	}
}

// TestDiscoverWritableIntermediateComponentRejected: a writable directory
// between the search/activation dir and the resolved version dir (e.g.
// plugins/rhvoice between plugins and plugins/rhvoice/1.0.0) can substitute
// the executable path. Discovery must walk and reject every component, not
// only the immediate resolved parent.
func TestDiscoverWritableIntermediateComponentRejected(t *testing.T) {
	t.Parallel()
	plugins := safeDir(t)
	nameDir := filepath.Join(plugins, "rhvoice")
	versionDir := filepath.Join(nameDir, "1.0.0")
	if err := os.MkdirAll(versionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{nameDir, versionDir} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(nameDir, 0o775); err != nil {
		t.Fatal(err)
	}
	writeExec(t, versionDir, "voicego-engine-rhvoice", 0o755)
	activation := filepath.Join(plugins, "voicego-engine-rhvoice")
	if err := os.Symlink(filepath.Join("rhvoice", "1.0.0", "voicego-engine-rhvoice"), activation); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	rep, err := DiscoverWithReport(plugins, nil)
	if err != nil {
		t.Fatalf("DiscoverWithReport: %v", err)
	}
	if _, ok := rep.Engines["rhvoice"]; ok {
		t.Fatal("engine behind a group-writable intermediate component was discovered")
	}
	if len(rep.PermissionErrors) != 1 {
		t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
	}
	issue := rep.PermissionErrors[0]
	if issue.Path != nameDir || issue.Mode.Perm() != 0o775 {
		t.Errorf("issue = %+v, want path %s mode 0775", issue, nameDir)
	}
	if !strings.Contains(issue.Detail, "group/world writable") ||
		!strings.Contains(issue.Detail, "ancestor") {
		t.Errorf("detail = %q, want ancestor + group/world writable", issue.Detail)
	}
}

// TestDiscoverWritableAncestorRejected: every ancestor component on both the
// entry-parent chain (including lexical parents of a symlinked search dir) and
// the resolved binary chain is validated back to a trusted root.
func TestDiscoverWritableAncestorRejected(t *testing.T) {
	t.Parallel()
	t.Run("entry parent ancestor", func(t *testing.T) {
		t.Parallel()
		outer := safeDir(t)
		holder := filepath.Join(outer, "holder")
		plugins := filepath.Join(holder, "plugins")
		if err := os.MkdirAll(plugins, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{holder, plugins} {
			if err := os.Chmod(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(holder, 0o775); err != nil {
			t.Fatal(err)
		}
		writeExec(t, plugins, "voicego-engine-anc", 0o755)

		rep, err := DiscoverWithReport(plugins, nil)
		if err != nil {
			t.Fatalf("DiscoverWithReport: %v", err)
		}
		if _, ok := rep.Engines["anc"]; ok {
			t.Fatal("engine under a group-writable entry-parent ancestor was discovered")
		}
		if len(rep.PermissionErrors) != 1 {
			t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
		}
		issue := rep.PermissionErrors[0]
		if issue.Path != holder || issue.Mode.Perm() != 0o775 {
			t.Errorf("issue = %+v, want path %s mode 0775", issue, holder)
		}
		if !strings.Contains(issue.Detail, "entry parent ancestor directory") ||
			!strings.Contains(issue.Detail, "group/world writable") {
			t.Errorf("detail = %q, want entry parent ancestor directory + group/world writable", issue.Detail)
		}
	})

	t.Run("resolved path ancestor", func(t *testing.T) {
		t.Parallel()
		entryDir := safeDir(t)
		targetRoot := safeDir(t)
		holder := filepath.Join(targetRoot, "holder")
		bundleDir := filepath.Join(holder, "rhvoice", "1.0.0")
		if err := os.MkdirAll(bundleDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{
			holder,
			filepath.Join(holder, "rhvoice"),
			bundleDir,
		} {
			if err := os.Chmod(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(holder, 0o775); err != nil {
			t.Fatal(err)
		}
		binary := writeExec(t, bundleDir, "voicego-engine-rhvoice", 0o755)
		if err := os.Symlink(binary, filepath.Join(entryDir, "voicego-engine-rhvoice")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}

		rep, err := DiscoverWithReport(entryDir, nil)
		if err != nil {
			t.Fatalf("DiscoverWithReport: %v", err)
		}
		if _, ok := rep.Engines["rhvoice"]; ok {
			t.Fatal("engine under a group-writable resolved-path ancestor was discovered")
		}
		if len(rep.PermissionErrors) != 1 {
			t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
		}
		issue := rep.PermissionErrors[0]
		if issue.Path != holder || issue.Mode.Perm() != 0o775 {
			t.Errorf("issue = %+v, want path %s mode 0775", issue, holder)
		}
		if !strings.Contains(issue.Detail, "resolved path ancestor directory") ||
			!strings.Contains(issue.Detail, "group/world writable") {
			t.Errorf("detail = %q, want resolved path ancestor + group/world writable", issue.Detail)
		}
	})

	t.Run("lexical ancestor of symlinked search dir", func(t *testing.T) {
		t.Parallel()
		realDir := safeDir(t)
		writeExec(t, realDir, "voicego-engine-lex", 0o755)
		outer := safeDir(t)
		wrap := filepath.Join(outer, "wrap")
		if err := os.Mkdir(wrap, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(wrap, 0o775); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(wrap, "plugins")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}

		rep, err := DiscoverWithReport(linkDir, nil)
		if err != nil {
			t.Fatalf("DiscoverWithReport: %v", err)
		}
		if _, ok := rep.Engines["lex"]; ok {
			t.Fatal("engine under a group-writable lexical symlink ancestor was discovered")
		}
		if len(rep.PermissionErrors) != 1 {
			t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
		}
		issue := rep.PermissionErrors[0]
		if issue.Path != wrap || issue.Mode.Perm() != 0o775 {
			t.Errorf("issue = %+v, want path %s mode 0775", issue, wrap)
		}
		if !strings.Contains(issue.Detail, "group/world writable") {
			t.Errorf("detail = %q, want group/world writable", issue.Detail)
		}
	})
}

type fakeFileInfo struct {
	name string
	mode os.FileMode
	sys  any
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return f.sys }

// TestDiscoverOwnerOnlyDirUnderWritableParentRejected: an owner-only 0700
// directory is not a trust anchor; a group-writable parent can rename/replace
// it, so the full ancestor chain to "/" must be validated.
func TestDiscoverOwnerOnlyDirUnderWritableParentRejected(t *testing.T) {
	t.Parallel()
	parent := filepath.Join(safeDir(t), "parent")
	plugins := filepath.Join(parent, "plugins")
	if err := os.MkdirAll(plugins, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(plugins, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o775); err != nil {
		t.Fatal(err)
	}
	writeExec(t, plugins, "voicego-engine-private", 0o755)

	rep, err := DiscoverWithReport(plugins, nil)
	if err != nil {
		t.Fatalf("DiscoverWithReport: %v", err)
	}
	if _, ok := rep.Engines["private"]; ok {
		t.Fatal("engine in 0700 dir under group-writable parent was discovered")
	}
	if len(rep.PermissionErrors) != 1 {
		t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
	}
	issue := rep.PermissionErrors[0]
	if issue.Path != parent || issue.Mode.Perm() != 0o775 {
		t.Errorf("issue = %+v, want path %s mode 0775", issue, parent)
	}
	if !strings.Contains(issue.Detail, "entry parent ancestor directory") ||
		!strings.Contains(issue.Detail, "group/world writable") {
		t.Errorf("detail = %q, want entry parent ancestor directory + group/world writable", issue.Detail)
	}
}

// TestDiscoverWritableStickySearchDirRejected: a world-writable sticky
// directory is not accepted as the enumerated entry-parent/search directory.
func TestDiscoverWritableStickySearchDirRejected(t *testing.T) {
	t.Parallel()
	plugins := filepath.Join(safeDir(t), "sticky-plugins")
	if err := os.Mkdir(plugins, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(plugins, os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
	writeExec(t, plugins, "voicego-engine-sticky", 0o755)

	rep, err := DiscoverWithReport(plugins, nil)
	if err != nil {
		t.Fatalf("DiscoverWithReport: %v", err)
	}
	if _, ok := rep.Engines["sticky"]; ok {
		t.Fatal("engine in world-writable sticky search dir was discovered")
	}
	if len(rep.PermissionErrors) != 1 {
		t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
	}
	issue := rep.PermissionErrors[0]
	if issue.Path != plugins || issue.Mode.Perm() != 0o777 {
		t.Errorf("issue = %+v, want path %s mode 0777", issue, plugins)
	}
	if !strings.Contains(issue.Detail, "group/world writable") {
		t.Errorf("detail = %q, want group/world writable", issue.Detail)
	}
}

// TestDiscoverSymlinkedCandidateStickyTargetRejected: a symlinked candidate
// resolving into a world-writable sticky directory is rejected even when the
// entry/search directory itself is safe.
func TestDiscoverSymlinkedCandidateStickyTargetRejected(t *testing.T) {
	t.Parallel()
	entryDir := safeDir(t)
	targetDir := filepath.Join(safeDir(t), "sticky-target")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(targetDir, os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
	binary := writeExec(t, targetDir, "voicego-engine-sticky-target", 0o755)
	if err := os.Symlink(binary, filepath.Join(entryDir, "voicego-engine-sticky-target")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	rep, err := DiscoverWithReport(entryDir, nil)
	if err != nil {
		t.Fatalf("DiscoverWithReport: %v", err)
	}
	if _, ok := rep.Engines["sticky-target"]; ok {
		t.Fatal("symlinked candidate into world-writable sticky dir was discovered")
	}
	if len(rep.PermissionErrors) != 1 {
		t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
	}
	issue := rep.PermissionErrors[0]
	if issue.Path != targetDir || issue.Mode.Perm() != 0o777 {
		t.Errorf("issue = %+v, want path %s mode 0777", issue, targetDir)
	}
	if !strings.Contains(issue.Detail, "resolved parent directory") ||
		!strings.Contains(issue.Detail, "group/world writable") {
		t.Errorf("detail = %q, want resolved parent directory + group/world writable", issue.Detail)
	}
}

// TestDiscoverSymlinkedCandidateWritableTargetRejected: the resolved target
// file itself must be non-group/world-writable.
func TestDiscoverSymlinkedCandidateWritableTargetRejected(t *testing.T) {
	t.Parallel()
	entryDir := safeDir(t)
	targetDir := safeDir(t)
	binary := writeExec(t, targetDir, "voicego-engine-writable-target", 0o777)
	if err := os.Symlink(binary, filepath.Join(entryDir, "voicego-engine-writable-target")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	rep, err := DiscoverWithReport(entryDir, nil)
	if err != nil {
		t.Fatalf("DiscoverWithReport: %v", err)
	}
	if _, ok := rep.Engines["writable-target"]; ok {
		t.Fatal("symlinked candidate with group/world-writable target was discovered")
	}
	if len(rep.PermissionErrors) != 1 {
		t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
	}
	issue := rep.PermissionErrors[0]
	if issue.Path != binary || issue.Mode.Perm() != 0o777 {
		t.Errorf("issue = %+v, want path %s mode 0777", issue, binary)
	}
	if !strings.Contains(issue.Detail, "group/world writable") {
		t.Errorf("detail = %q, want group/world writable", issue.Detail)
	}
}

// TestValidateDirPermissionsStickyAndOwnership covers the sticky/ownership
// matrix: root-owned sticky dirs are allowed only as strict ancestors,
// writable non-sticky dirs and sticky targets are rejected, and foreign or
// unknown ownership is rejected.
func TestValidateDirPermissionsStickyAndOwnership(t *testing.T) {
	t.Parallel()
	euid := uint32(os.Geteuid())
	dirMode := func(m os.FileMode) os.FileMode { return os.ModeDir | m }
	foreignUID := uint32(4242)
	if foreignUID == euid {
		foreignUID++
	}
	cases := []struct {
		name           string
		fi             os.FileInfo
		strictAncestor bool
		wantBad        bool
		wantSub        string
	}{
		{
			name: "root-owned sticky /tmp allowed as strict ancestor",
			fi: fakeFileInfo{
				name: "tmp",
				mode: dirMode(os.ModeSticky | 0o777),
				sys:  &syscall.Stat_t{Uid: 0},
			},
			strictAncestor: true,
		},
		{
			name: "root-owned sticky rejected as entry/search or resolved parent",
			fi: fakeFileInfo{
				name: "tmp",
				mode: dirMode(os.ModeSticky | 0o777),
				sys:  &syscall.Stat_t{Uid: 0},
			},
			wantBad: true,
			wantSub: "group/world writable",
		},
		{
			name: "root-owned 1777 without sticky rejected",
			fi: fakeFileInfo{
				name: "tmp",
				mode: dirMode(0o777),
				sys:  &syscall.Stat_t{Uid: 0},
			},
			strictAncestor: true,
			wantBad:        true,
			wantSub:        "group/world writable",
		},
		{
			name: "non-root sticky writable rejected",
			fi: fakeFileInfo{
				name: "shared",
				mode: dirMode(os.ModeSticky | 0o777),
				sys:  &syscall.Stat_t{Uid: euid},
			},
			strictAncestor: true,
			wantBad:        true,
			wantSub:        "group/world writable",
		},
		{
			name: "foreign uid rejected",
			fi: fakeFileInfo{
				name: "foreign",
				mode: dirMode(0o755),
				sys:  &syscall.Stat_t{Uid: foreignUID},
			},
			strictAncestor: true,
			wantBad:        true,
			wantSub:        "improperly owned",
		},
		{
			name: "unknown ownership rejected",
			fi: fakeFileInfo{
				name: "unknown",
				mode: dirMode(0o755),
			},
			strictAncestor: true,
			wantBad:        true,
			wantSub:        "ownership cannot be determined",
		},
		{
			name: "root-owned 0755 allowed",
			fi: fakeFileInfo{
				name: "usr",
				mode: dirMode(0o755),
				sys:  &syscall.Stat_t{Uid: 0},
			},
			strictAncestor: true,
		},
		{
			name: "current-user 0755 allowed",
			fi: fakeFileInfo{
				name: "home",
				mode: dirMode(0o755),
				sys:  &syscall.Stat_t{Uid: euid},
			},
			strictAncestor: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issue, bad := validateDirPermissions("eng", "/some/dir", "ancestor directory", tc.fi, tc.strictAncestor)
			if bad != tc.wantBad {
				t.Fatalf("bad = %v (issue %+v), want %v", bad, issue, tc.wantBad)
			}
			if tc.wantBad && !strings.Contains(issue.Detail, tc.wantSub) {
				t.Errorf("detail = %q, want %q", issue.Detail, tc.wantSub)
			}
		})
	}
}

// TestValidateFilePermissions: the resolved executable must be non-group/
// world-writable and owned by root or the current user.
func TestValidateFilePermissions(t *testing.T) {
	t.Parallel()
	euid := uint32(os.Geteuid())
	foreignUID := uint32(4242)
	if foreignUID == euid {
		foreignUID++
	}
	cases := []struct {
		name    string
		fi      os.FileInfo
		wantBad bool
		wantSub string
	}{
		{
			name: "current-user 0755 allowed",
			fi: fakeFileInfo{
				name: "voicego-engine-x",
				mode: 0o755,
				sys:  &syscall.Stat_t{Uid: euid},
			},
		},
		{
			name: "root-owned 0755 allowed",
			fi: fakeFileInfo{
				name: "voicego-engine-x",
				mode: 0o755,
				sys:  &syscall.Stat_t{Uid: 0},
			},
		},
		{
			name: "group-writable rejected",
			fi: fakeFileInfo{
				name: "voicego-engine-x",
				mode: 0o775,
				sys:  &syscall.Stat_t{Uid: euid},
			},
			wantBad: true,
			wantSub: "group/world writable",
		},
		{
			name: "foreign owner rejected",
			fi: fakeFileInfo{
				name: "voicego-engine-x",
				mode: 0o755,
				sys:  &syscall.Stat_t{Uid: foreignUID},
			},
			wantBad: true,
			wantSub: "improperly owned",
		},
		{
			name: "unknown owner rejected",
			fi: fakeFileInfo{
				name: "voicego-engine-x",
				mode: 0o755,
			},
			wantBad: true,
			wantSub: "ownership cannot be determined",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issue, bad := validateFilePermissions("eng", "/some/voicego-engine-x", tc.fi)
			if bad != tc.wantBad {
				t.Fatalf("bad = %v (issue %+v), want %v", bad, issue, tc.wantBad)
			}
			if tc.wantBad && !strings.Contains(issue.Detail, tc.wantSub) {
				t.Errorf("detail = %q, want %q", issue.Detail, tc.wantSub)
			}
		})
	}
}

// TestOverflowTranslationActive: only a user-namespace uid_map that maps
// neither host root nor overflowUID as an inside id makes an observed
// overflow uid an unambiguous overflow translation.
func TestOverflowTranslationActive(t *testing.T) {
	t.Parallel()
	const overflow uint32 = defaultOverflowUID
	cases := []struct {
		name     string
		uidMap   string
		overflow uint32
		want     bool
	}{
		{
			name:     "initial namespace identity mapping",
			uidMap:   "         0          0 4294967295\n",
			overflow: overflow,
			want:     false,
		},
		{
			name:     "systemd user namespace mapping current uid only",
			uidMap:   "      1000       1000          1\n",
			overflow: overflow,
			want:     true,
		},
		{
			name:     "user namespace mapping uid to root",
			uidMap:   "         0       1000          1\n",
			overflow: overflow,
			want:     true,
		},
		{
			name:     "host root mapped keeps overflow genuine",
			uidMap:   "         0          0          1\n",
			overflow: overflow,
			want:     false,
		},
		{
			name:     "overflow uid mapped as genuine inside id",
			uidMap:   "         0       1000      65536\n",
			overflow: overflow,
			want:     false,
		},
		{
			name:     "malformed map is conservative",
			uidMap:   "0 1000\n",
			overflow: overflow,
			want:     false,
		},
		{
			name:     "empty map is conservative",
			uidMap:   "",
			overflow: overflow,
			want:     false,
		},
		{
			name:     "custom overflow uid unmapped",
			uidMap:   "      1000       1000          1\n",
			overflow: 65000,
			want:     true,
		},
		{
			name:     "custom overflow uid mapped inside",
			uidMap:   "      1000       1000          1\n      65000      65000          1\n",
			overflow: 65000,
			want:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := overflowTranslationActive([]byte(tc.uidMap), tc.overflow)
			if got != tc.want {
				t.Fatalf("overflowTranslationActive(%q, %d) = %v, want %v", tc.uidMap, tc.overflow, got, tc.want)
			}
		})
	}
}

// TestValidatePermissionsOverflowNamespace reproduces the unprivileged
// systemd user-unit sandbox (ReadWritePaths/ProtectSystem): host root stats
// as overflow uid 65534 for /, /home and root-owned engine binaries. Overflow
// directories are accepted only for non-group/world-writable traversal; an
// overflow engine-binary leaf is rejected by default and accepted only when
// the entire traversal chain is observably root/overflow-owned. Foreign
// owners, genuine 65534 owners outside a user namespace, sticky /tmp
// ancestors, and writable overflow-owned entries stay rejected.
func TestValidatePermissionsOverflowNamespace(t *testing.T) {
	t.Parallel()
	euid := uint32(os.Geteuid())
	if euid == defaultOverflowUID {
		// The policy's euid must be distinguishable from the overflow uid for
		// these matrix assertions to be meaningful.
		euid = 1000
	}
	foreignUID := uint32(4242)
	if foreignUID == euid || foreignUID == defaultOverflowUID {
		foreignUID = 4243
	}
	dirMode := func(m os.FileMode) os.FileMode { return os.ModeDir | m }
	overflow := defaultOverflowUID
	active := ownershipPolicy{euid: euid, overflowUID: overflow, overflowActive: true}
	inactive := ownershipPolicy{euid: euid, overflowUID: overflow, overflowActive: false}
	cases := []struct {
		name           string
		policy         ownershipPolicy
		fi             os.FileInfo
		strictAncestor bool
		wantBad        bool
		wantSub        string
	}{
		{
			name:   "overflow root-owned 0755 ancestor allowed",
			policy: active,
			fi: fakeFileInfo{
				name: "home",
				mode: dirMode(0o755),
				sys:  &syscall.Stat_t{Uid: overflow},
			},
			strictAncestor: true,
		},
		{
			name:   "overflow root-owned 0755 entry parent allowed",
			policy: active,
			fi: fakeFileInfo{
				name: "voicego",
				mode: dirMode(0o755),
				sys:  &syscall.Stat_t{Uid: overflow},
			},
		},
		{
			name:   "overflow root-owned group-writable rejected",
			policy: active,
			fi: fakeFileInfo{
				name: "home",
				mode: dirMode(0o775),
				sys:  &syscall.Stat_t{Uid: overflow},
			},
			strictAncestor: true,
			wantBad:        true,
			wantSub:        "group/world writable",
		},
		{
			name:   "overflow sticky /tmp ancestor still rejected (no root-sticky exemption)",
			policy: active,
			fi: fakeFileInfo{
				name: "tmp",
				mode: dirMode(os.ModeSticky | 0o777),
				sys:  &syscall.Stat_t{Uid: overflow},
			},
			strictAncestor: true,
			wantBad:        true,
			wantSub:        "group/world writable",
		},
		{
			name:   "foreign uid rejected even in overflow namespace",
			policy: active,
			fi: fakeFileInfo{
				name: "foreign",
				mode: dirMode(0o755),
				sys:  &syscall.Stat_t{Uid: foreignUID},
			},
			strictAncestor: true,
			wantBad:        true,
			wantSub:        "improperly owned",
		},
		{
			name:   "genuine overflow uid rejected outside user namespace",
			policy: inactive,
			fi: fakeFileInfo{
				name: "nobody",
				mode: dirMode(0o755),
				sys:  &syscall.Stat_t{Uid: overflow},
			},
			strictAncestor: true,
			wantBad:        true,
			wantSub:        "improperly owned",
		},
		{
			name:   "current-user 0755 still allowed in overflow namespace",
			policy: active,
			fi: fakeFileInfo{
				name: "plugins",
				mode: dirMode(0o755),
				sys:  &syscall.Stat_t{Uid: euid},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issue, bad := validateDirPermissionsWith(tc.policy, "eng", "/some/dir", "ancestor directory", tc.fi, tc.strictAncestor)
			if bad != tc.wantBad {
				t.Fatalf("bad = %v (issue %+v), want %v", bad, issue, tc.wantBad)
			}
			if tc.wantBad && !strings.Contains(issue.Detail, tc.wantSub) {
				t.Errorf("detail = %q, want %q", issue.Detail, tc.wantSub)
			}
		})
	}

	fileCases := []struct {
		name             string
		policy           ownershipPolicy
		fi               os.FileInfo
		allowOverflowDir bool
		wantBad          bool
		wantSub          string
	}{
		{
			name:   "overflow root-owned engine binary rejected without root-controlled chain",
			policy: active,
			fi: fakeFileInfo{
				name: "voicego-engine-espeak-ng",
				mode: 0o755,
				sys:  &syscall.Stat_t{Uid: overflow},
			},
			wantBad: true,
			wantSub: "improperly owned",
		},
		{
			name:   "overflow root-owned engine binary allowed with root-controlled chain",
			policy: active,
			fi: fakeFileInfo{
				name: "voicego-engine-espeak-ng",
				mode: 0o755,
				sys:  &syscall.Stat_t{Uid: overflow},
			},
			allowOverflowDir: true,
		},
		{
			name:   "overflow root-owned writable binary rejected",
			policy: active,
			fi: fakeFileInfo{
				name: "voicego-engine-espeak-ng",
				mode: 0o775,
				sys:  &syscall.Stat_t{Uid: overflow},
			},
			allowOverflowDir: true,
			wantBad:          true,
			wantSub:          "group/world writable",
		},
		{
			name:   "genuine overflow-owned binary rejected outside user namespace",
			policy: inactive,
			fi: fakeFileInfo{
				name: "voicego-engine-espeak-ng",
				mode: 0o755,
				sys:  &syscall.Stat_t{Uid: overflow},
			},
			allowOverflowDir: true,
			wantBad:          true,
			wantSub:          "improperly owned",
		},
		{
			name:   "foreign-owned binary rejected in overflow namespace",
			policy: active,
			fi: fakeFileInfo{
				name: "voicego-engine-espeak-ng",
				mode: 0o755,
				sys:  &syscall.Stat_t{Uid: foreignUID},
			},
			allowOverflowDir: true,
			wantBad:          true,
			wantSub:          "improperly owned",
		},
		{
			name:   "current-user engine binary allowed without overflow chain",
			policy: active,
			fi: fakeFileInfo{
				name: "voicego-engine-espeak-ng",
				mode: 0o755,
				sys:  &syscall.Stat_t{Uid: euid},
			},
		},
		{
			name:   "root-owned engine binary allowed without overflow chain",
			policy: active,
			fi: fakeFileInfo{
				name: "voicego-engine-espeak-ng",
				mode: 0o755,
				sys:  &syscall.Stat_t{Uid: 0},
			},
		},
	}
	for _, tc := range fileCases {
		t.Run(tc.name, func(t *testing.T) {
			issue, bad := validateFilePermissionsWith(tc.policy, "eng", "/some/voicego-engine-espeak-ng", tc.fi, tc.allowOverflowDir)
			if bad != tc.wantBad {
				t.Fatalf("bad = %v (issue %+v), want %v", bad, issue, tc.wantBad)
			}
			if tc.wantBad && !strings.Contains(issue.Detail, tc.wantSub) {
				t.Errorf("detail = %q, want %q", issue.Detail, tc.wantSub)
			}
		})
	}
}
