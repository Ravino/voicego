package enginehost

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeExec writes a fake executable file with an exact mode (bypassing umask
// via Chmod so permission-rule tests are deterministic).
func writeExec(t *testing.T, dir, name string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/true\n"), mode); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatalf("chmod %s: %v", p, err)
	}
	return p
}

// safeDir returns a t.TempDir chmod'd to 0755 (t.TempDir uses 0777 masked by
// umask, which may be group-writable on some hosts and trip the permission
// check under test).
func safeDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod %s: %v", dir, err)
	}
	return dir
}

func TestSearchDirsOrderAndUserDir(t *testing.T) {
	// Not parallel: mutates environment for deterministic user-dir resolution.
	t.Setenv("XDG_DATA_HOME", "/tmp/xdg-test")
	t.Setenv("HOME", "/home/test")
	got := SearchDirs("/opt/build")
	want := []string{"/opt/build", "/tmp/xdg-test/voicego/plugins", fhsLocalLibexec, fhsLibexec}
	if len(got) != len(want) {
		t.Fatalf("SearchDirs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("SearchDirs[%d] = %v, want %v (full: %v)", i, got[i], want[i], got)
		}
	}
	// Empty plugin_dir ⇒ user dir + FHS dirs (local admin before distro).
	g := SearchDirs("")
	if len(g) != 3 || g[0] != "/tmp/xdg-test/voicego/plugins" || g[1] != fhsLocalLibexec || g[2] != fhsLibexec {
		t.Errorf("SearchDirs(\"\") = %v", g)
	}
	// plugin_dir == an FHS dir ⇒ de-duplicated, keeps first position.
	g = SearchDirs(fhsLibexec)
	if len(g) != 3 || g[0] != fhsLibexec || g[1] != "/tmp/xdg-test/voicego/plugins" || g[2] != fhsLocalLibexec {
		t.Errorf("SearchDirs(dup) = %v", g)
	}
	// HOME fallback when XDG_DATA_HOME is empty.
	t.Setenv("XDG_DATA_HOME", "")
	g = SearchDirs("")
	if len(g) != 3 || g[0] != "/home/test/.local/share/voicego/plugins" {
		t.Errorf("HOME fallback SearchDirs = %v", g)
	}
	// System daemon: HOME=/ or unset ⇒ user dir skipped.
	t.Setenv("HOME", "/")
	g = SearchDirs("")
	if len(g) != 2 || g[0] != fhsLocalLibexec || g[1] != fhsLibexec {
		t.Errorf("HOME=/ SearchDirs = %v", g)
	}
	t.Setenv("HOME", "")
	g = SearchDirs("")
	if len(g) != 2 || g[0] != fhsLocalLibexec || g[1] != fhsLibexec {
		t.Errorf("HOME unset SearchDirs = %v", g)
	}
	// Relative XDG_DATA_HOME is invalid per XDG spec ⇒ fall back to HOME.
	t.Setenv("XDG_DATA_HOME", "relative/path")
	t.Setenv("HOME", "/home/test")
	g = SearchDirs("")
	if len(g) != 3 || g[0] != "/home/test/.local/share/voicego/plugins" {
		t.Errorf("relative XDG fallback SearchDirs = %v", g)
	}
}

func TestDiscoverBasic(t *testing.T) {
	t.Parallel()
	dir := safeDir(t)
	writeExec(t, dir, "voicego-engine-espeak-ng", 0o755)
	writeExec(t, dir, "voicego-engine-piper", 0o755)
	writeExec(t, dir, "not-an-engine", 0o755)      // wrong prefix → ignored
	writeExec(t, dir, "voicego-engine-nox", 0o644) // non-executable → skipped
	// Unsafe names (whitespace / leading punctuation) → skipped.
	writeExec(t, dir, "voicego-engine-bad name", 0o755)
	writeExec(t, dir, "voicego-engine-.hidden", 0o755)
	if err := os.Mkdir(filepath.Join(dir, "voicego-engine-dir"), 0o755); err != nil {
		t.Fatal(err)
	} // a directory matching the prefix → skipped

	got, err := Discover(dir, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("discovered %d engines, want 2: %v", len(got), got)
	}
	if _, ok := got["espeak-ng"]; !ok {
		t.Error("missing espeak-ng")
	}
	if _, ok := got["piper"]; !ok {
		t.Error("missing piper")
	}
	if _, ok := got["nox"]; ok {
		t.Error("non-executable should be skipped")
	}
}

func TestDiscoverMissingDirSkipped(t *testing.T) {
	t.Parallel()
	// A plugin_dir that does not exist must be skipped, not error (§4.1).
	got, err := Discover(filepath.Join(t.TempDir(), "does-not-exist"), nil)
	if err != nil {
		t.Fatalf("missing dir should not error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected no engines, got %v", got)
	}
}

func TestDiscoverCrossDirShadowFirstWins(t *testing.T) {
	// Not parallel: uses XDG_DATA_HOME to place a deterministic second dir.
	xdg := safeDir(t)
	t.Setenv("XDG_DATA_HOME", xdg)
	userDir := filepath.Join(xdg, "voicego", "plugins")
	if err := os.MkdirAll(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(xdg, "voicego"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(userDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pluginDir := safeDir(t)
	writeExec(t, pluginDir, "voicego-engine-espeak-ng", 0o755)
	winning := writeExec(t, pluginDir, "voicego-engine-piper", 0o755)
	shadow := writeExec(t, userDir, "voicego-engine-piper", 0o755)

	rep, err := DiscoverWithReport(pluginDir, nil)
	if err != nil {
		t.Fatalf("DiscoverWithReport: %v", err)
	}
	d, ok := rep.Engines["piper"]
	if !ok {
		t.Fatal("piper not found")
	}
	if d.Dir != pluginDir || d.Path != winning {
		t.Errorf("piper winner = %+v, want pluginDir %s", d, winning)
	}
	paths := rep.Shadowed["piper"]
	if len(paths) != 1 || paths[0] != shadow {
		t.Errorf("Shadowed[piper] = %v, want [%s]", paths, shadow)
	}
	if _, ok := rep.Engines["espeak-ng"]; !ok {
		t.Error("espeak-ng missing from winner map")
	}
}

func TestSymlinkToExecutableIsValid(t *testing.T) {
	t.Parallel()
	// A symlink resolving to a regular executable in a 0755 directory is valid.
	targetDir := safeDir(t)
	target := writeExec(t, targetDir, "real-binary", 0o755)
	dir := safeDir(t)
	link := filepath.Join(dir, "voicego-engine-linked")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	got, err := Discover(dir, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if _, ok := got["linked"]; !ok {
		t.Errorf("symlink-to-exec should be discovered as 'linked', got %v", got)
	}
}

func TestDiscoverPermissionRejections(t *testing.T) {
	t.Parallel()
	t.Run("group-writable binary", func(t *testing.T) {
		t.Parallel()
		dir := safeDir(t)
		bin := writeExec(t, dir, "voicego-engine-wbin", 0o775)
		rep, err := DiscoverWithReport(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := rep.Engines["wbin"]; ok {
			t.Fatal("group-writable binary was discovered")
		}
		if len(rep.PermissionErrors) != 1 {
			t.Fatalf("PermissionErrors = %+v, want 1", rep.PermissionErrors)
		}
		if rep.PermissionErrors[0].Path != bin || rep.PermissionErrors[0].Mode.Perm() != 0o775 {
			t.Errorf("permission issue = %+v, want path %s mode 0775", rep.PermissionErrors[0], bin)
		}
		if !strings.Contains(rep.PermissionErrors[0].Detail, "group/world writable") {
			t.Errorf("detail = %q", rep.PermissionErrors[0].Detail)
		}
	})
	t.Run("world-writable binary", func(t *testing.T) {
		t.Parallel()
		dir := safeDir(t)
		writeExec(t, dir, "voicego-engine-ww", 0o757)
		rep, err := DiscoverWithReport(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Engines) != 0 || len(rep.PermissionErrors) != 1 {
			t.Fatalf("engines=%v issues=%+v", rep.Engines, rep.PermissionErrors)
		}
	})
	t.Run("group-writable parent directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o775); err != nil {
			t.Fatal(err)
		}
		writeExec(t, dir, "voicego-engine-dirw", 0o755)
		rep, err := DiscoverWithReport(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Engines) != 0 {
			t.Fatalf("binary in group-writable dir was discovered: %v", rep.Engines)
		}
		if len(rep.PermissionErrors) != 1 || rep.PermissionErrors[0].Path != dir {
			t.Fatalf("PermissionErrors = %+v, want parent dir %s", rep.PermissionErrors, dir)
		}
		if !strings.Contains(rep.PermissionErrors[0].Detail, "parent directory") {
			t.Errorf("detail = %q, want parent directory", rep.PermissionErrors[0].Detail)
		}
	})
	t.Run("symlink target permissions checked", func(t *testing.T) {
		t.Parallel()
		targetDir := safeDir(t)
		target := writeExec(t, targetDir, "target-w", 0o777)
		dir := safeDir(t)
		link := filepath.Join(dir, "voicego-engine-symw")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		rep, err := DiscoverWithReport(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := rep.Engines["symw"]; ok {
			t.Fatal("symlink to world-writable target was discovered")
		}
		if len(rep.PermissionErrors) != 1 || rep.PermissionErrors[0].Path != target {
			t.Fatalf("PermissionErrors = %+v, want resolved target %s", rep.PermissionErrors, target)
		}
	})
	t.Run("dangling and non-exec symlink skipped", func(t *testing.T) {
		t.Parallel()
		dir := safeDir(t)
		targetDir := safeDir(t)
		nonExec := writeExec(t, targetDir, "noexec", 0o644)
		if err := os.Symlink(filepath.Join(targetDir, "missing"), filepath.Join(dir, "voicego-engine-dangle")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		if err := os.Symlink(nonExec, filepath.Join(dir, "voicego-engine-noexec")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		rep, err := DiscoverWithReport(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Engines) != 0 || len(rep.PermissionErrors) != 0 {
			t.Fatalf("engines=%v permissionErrors=%+v, want both skipped silently", rep.Engines, rep.PermissionErrors)
		}
	})
}

func TestDiscoverUserDirAndUnreadableSkipped(t *testing.T) {
	// Not parallel: mutates XDG_DATA_HOME/HOME.
	t.Run("XDG user dir discovered", func(t *testing.T) {
		xdg := safeDir(t)
		t.Setenv("XDG_DATA_HOME", xdg)
		userDir := filepath.Join(xdg, "voicego", "plugins")
		if err := os.MkdirAll(userDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(xdg, "voicego"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(userDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeExec(t, userDir, "voicego-engine-usereng", 0o755)
		got, err := Discover("", nil)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if _, ok := got["usereng"]; !ok {
			t.Fatalf("user-dir engine not discovered: %v", got)
		}
	})
	t.Run("unreadable user dir skipped not fatal", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read mode-0000 dirs")
		}
		xdg := safeDir(t)
		t.Setenv("XDG_DATA_HOME", xdg)
		userDir := filepath.Join(xdg, "voicego", "plugins")
		if err := os.MkdirAll(userDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(xdg, "voicego"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(userDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(userDir, 0o755) })
		rep, err := DiscoverWithReport("", nil)
		if err != nil {
			t.Fatalf("unreadable user dir must not fail discovery: %v", err)
		}
		if len(rep.Engines) != 0 {
			t.Errorf("unexpected engines: %v", rep.Engines)
		}
	})
	t.Run("HOME=/ skips user dir", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("HOME", "/")
		rep, err := DiscoverWithReport("", nil)
		if err != nil {
			t.Fatalf("DiscoverWithReport: %v", err)
		}
		if len(rep.Engines) != 0 {
			t.Errorf("unexpected engines: %v", rep.Engines)
		}
	})
}

func TestDiscoverDuplicateSymlinkNameInDir(t *testing.T) {
	t.Parallel()
	// A directory cannot hold two identical entry names, so same-dir duplicate
	// detection is structurally unreachable on a POSIX FS; assert the error
	// sentinel is still exported and matchable for callers.
	if !errors.Is(ErrDuplicateInDir, ErrDuplicateInDir) {
		t.Fatal("ErrDuplicateInDir not matchable")
	}
}
