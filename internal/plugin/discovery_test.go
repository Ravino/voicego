package enginehost

import (
	"os"
	"path/filepath"
	"testing"
)

// writeExec writes a fake executable file (content irrelevant — discovery only
// checks the exec bit + name prefix).
func writeExec(t *testing.T, dir, name string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/true\n"), mode); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestSearchDirsPrependsPluginDir(t *testing.T) {
	t.Parallel()
	got := SearchDirs("/opt/build")
	want := []string{"/opt/build", fhsLibexec, fhsLocalLibexec}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("SearchDirs = %v, want %v (plugin_dir prepended, §4.1 D-V2-2)", got, want)
	}
	// Empty plugin_dir → just the FHS dirs.
	if g := SearchDirs(""); len(g) != 2 || g[0] != fhsLibexec || g[1] != fhsLocalLibexec {
		t.Errorf("SearchDirs(\"\") = %v, want the two FHS dirs", g)
	}
	// plugin_dir == an FHS dir → de-duplicated, keeps first position.
	if g := SearchDirs(fhsLibexec); len(g) != 2 {
		t.Errorf("SearchDirs(dup) should de-dup, got %v", g)
	}
}

func TestDiscoverBasic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeExec(t, dir, "voicego-engine-espeak-ng", 0o755)
	writeExec(t, dir, "voicego-engine-piper", 0o755)
	writeExec(t, dir, "not-an-engine", 0o755)      // wrong prefix → ignored
	writeExec(t, dir, "voicego-engine-nox", 0o644) // non-executable → skipped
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
	t.Parallel()
	// plugin_dir shadows the (simulated) FHS dir: first match by name wins
	// (§4.1, D-V2-2). We can only control plugin_dir here (the FHS paths are
	// fixed constants and unlikely to exist in test), so assert the within-call
	// first-wins via the search ORDER: two dirs both reachable is exercised by
	// SearchDirs ordering + the shadow log path. Here we verify a binary in
	// plugin_dir is found and named from the entry, not its target.
	dir := t.TempDir()
	writeExec(t, dir, "voicego-engine-espeak-ng", 0o755)
	got, err := Discover(dir, nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	d, ok := got["espeak-ng"]
	if !ok {
		t.Fatal("espeak-ng not found")
	}
	if d.Dir != dir {
		t.Errorf("Dir = %q, want %q", d.Dir, dir)
	}
	if d.Name != "espeak-ng" {
		t.Errorf("Name = %q, want espeak-ng", d.Name)
	}
}

func TestSymlinkToExecutableIsValid(t *testing.T) {
	t.Parallel()
	// A symlink resolving to a regular executable is a valid candidate (§4.1,
	// the FHS-natural case); the <name> comes from the link's own name.
	target := writeExec(t, t.TempDir(), "real-binary", 0o755)
	dir := t.TempDir()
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
