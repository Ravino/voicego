package pluginmgr

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindSystemLibraryFollowsSymlinkedSoname(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	real := filepath.Join(dir, "libfixture.so.1.2.3")
	writeTestFile(t, real, []byte("fixture library"), 0o644)
	link := filepath.Join(dir, "libfixture.so.1")
	if err := os.Symlink("libfixture.so.1.2.3", link); err != nil {
		t.Fatalf("symlink library: %v", err)
	}
	chain := filepath.Join(dir, "libfixture-chain.so.1")
	if err := os.Symlink("libfixture.so.1", chain); err != nil {
		t.Fatalf("symlink chain: %v", err)
	}
	dirEntry := filepath.Join(dir, "libdir.so.1")
	if err := os.Mkdir(dirEntry, 0o755); err != nil {
		t.Fatalf("mkdir dir entry: %v", err)
	}
	if err := os.Symlink("libdir.so.1", filepath.Join(dir, "libdirlink.so.1")); err != nil {
		t.Fatalf("symlink to dir: %v", err)
	}
	if err := os.Symlink("missing.so.1", filepath.Join(dir, "libdangling.so.1")); err != nil {
		t.Fatalf("dangling symlink: %v", err)
	}
	if err := os.Symlink("libfixture.so.1", filepath.Join(sub, "libfixture.so.1")); err != nil {
		t.Fatalf("subdir symlink: %v", err)
	}
	t.Setenv("LD_LIBRARY_PATH", dir)

	wantTarget, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatalf("resolve fixture target: %v", err)
	}
	for _, soname := range []string{"libfixture.so.1", "libfixture-chain.so.1", link} {
		got, ok := findSystemLibrary(soname, os.Getenv)
		if !ok {
			t.Fatalf("findSystemLibrary(%q) reported missing", soname)
		}
		if got != wantTarget {
			t.Fatalf("findSystemLibrary(%q) = %q, want resolved target %q", soname, got, wantTarget)
		}
	}
	for _, soname := range []string{
		"libdir.so.1", "libdirlink.so.1", "libdangling.so.1",
		"sub/libfixture.so.1", "../libfixture.so.1", "..", ".",
	} {
		if got, ok := findSystemLibrary(soname, os.Getenv); ok {
			t.Fatalf("findSystemLibrary(%q) = %q, want rejection", soname, got)
		}
	}
}
