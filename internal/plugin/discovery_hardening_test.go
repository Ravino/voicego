package enginehost

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
