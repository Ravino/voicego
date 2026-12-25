package testutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tmpEnv(vals map[string]string) func(string) string {
	return func(key string) string { return vals[key] }
}

func tmpCanon(t *testing.T, path string) string {
	t.Helper()
	canon, err := canonicalScratchPath(path)
	if err != nil {
		t.Fatalf("canonicalScratchPath(%q): %v", path, err)
	}
	return canon
}

// tmpBase returns a private (0700) test base directory. testing.T.TempDir
// creates its numbered leaf with 0777 before the host umask (0007 here),
// yielding 0770, which the fail-closed scratch-root guard rightly rejects.
func tmpBase(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatalf("chmod %s: %v", base, err)
	}
	return base
}

func tmpDir(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func assertTmpDirMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if !fi.IsDir() {
		t.Fatalf("%s is not a directory", path)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %04o, want %04o", path, got, want)
	}
}

func requireTmpError(t *testing.T, err error, contains ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("resolveTmpRoot succeeded, want error")
	}
	msg := err.Error()
	for _, want := range contains {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not contain %q", msg, want)
		}
	}
}

func TestResolveTmpRootDefaultCreatesOwnerOnlyDir(t *testing.T) {
	base := tmpBase(t)
	want := filepath.Join(tmpCanon(t, base), "tmp")

	got, err := resolveTmpRoot(base, tmpEnv(nil))
	if err != nil {
		t.Fatalf("resolveTmpRoot: %v", err)
	}
	if got != want {
		t.Fatalf("root = %q, want %q", got, want)
	}
	assertTmpDirMode(t, got, 0o700)
}

func TestResolveTmpRootExplicitPrecedenceAndCreation(t *testing.T) {
	base := tmpBase(t)
	voicegoDir := filepath.Join(base, "voicego")
	testDir := filepath.Join(base, "test")
	tmpDir(t, voicegoDir, 0o700)
	tmpDir(t, testDir, 0o700)

	got, err := resolveTmpRoot(base, tmpEnv(map[string]string{
		"VOICEGO_TEST_TMP_ROOT": voicegoDir,
		"TEST_TMP_ROOT":         testDir,
	}))
	if err != nil {
		t.Fatalf("resolveTmpRoot: %v", err)
	}
	if want := tmpCanon(t, voicegoDir); got != want {
		t.Fatalf("root = %q, want VOICEGO_TEST_TMP_ROOT %q", got, want)
	}

	got, err = resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": testDir}))
	if err != nil {
		t.Fatalf("resolveTmpRoot(TEST_TMP_ROOT): %v", err)
	}
	if want := tmpCanon(t, testDir); got != want {
		t.Fatalf("root = %q, want TEST_TMP_ROOT %q", got, want)
	}

	missing := filepath.Join(base, "missing", "nested")
	got, err = resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": missing}))
	if err != nil {
		t.Fatalf("resolveTmpRoot(missing safe root): %v", err)
	}
	if want := tmpCanon(t, missing); got != want {
		t.Fatalf("root = %q, want created %q", got, want)
	}
	assertTmpDirMode(t, got, 0o700)
}

func TestResolveTmpRootTMPDIRUnderExplicit(t *testing.T) {
	base := tmpBase(t)
	root := filepath.Join(base, "root")
	runDir := filepath.Join(root, ".ab")
	tmpDir(t, root, 0o700)
	tmpDir(t, runDir, 0o700)

	got, err := resolveTmpRoot(base, tmpEnv(map[string]string{
		"TEST_TMP_ROOT": root,
		"TMPDIR":        runDir,
	}))
	if err != nil {
		t.Fatalf("resolveTmpRoot: %v", err)
	}
	if want := tmpCanon(t, runDir); got != want {
		t.Fatalf("root = %q, want per-run TMPDIR %q", got, want)
	}
}

func TestResolveTmpRootAmbientTMPDIRIgnoredWithSafeExplicit(t *testing.T) {
	base := tmpBase(t)
	explicit := filepath.Join(base, "explicit")
	tmpDir(t, explicit, 0o700)

	got, err := resolveTmpRoot(base, tmpEnv(map[string]string{
		"TEST_TMP_ROOT": explicit,
		"TMPDIR":        "/tmp",
	}))
	if err != nil {
		t.Fatalf("resolveTmpRoot: %v", err)
	}
	if want := tmpCanon(t, explicit); got != want {
		t.Fatalf("root = %q, want explicit %q", got, want)
	}
}

func TestResolveTmpRootExplicitTMPDIRCreatesSafeDir(t *testing.T) {
	base := tmpBase(t)
	ambient := filepath.Join(base, "ambient")

	got, err := resolveTmpRoot(base, tmpEnv(map[string]string{"TMPDIR": ambient}))
	if err != nil {
		t.Fatalf("resolveTmpRoot(TMPDIR): %v", err)
	}
	if want := tmpCanon(t, ambient); got != want {
		t.Fatalf("root = %q, want %q", got, want)
	}
	assertTmpDirMode(t, got, 0o700)
}

func TestResolveTmpRootRejectsSharedTMPDIR(t *testing.T) {
	base := tmpBase(t)
	fi, err := os.Stat("/tmp")
	if err != nil {
		t.Skipf("stat /tmp: %v", err)
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm()&0o022 == 0 {
		t.Skipf("/tmp is not a shared sticky directory (mode %v)", fi.Mode())
	}

	_, err = resolveTmpRoot(base, tmpEnv(map[string]string{"TMPDIR": "/tmp"}))
	requireTmpError(t, err, "TMPDIR", "/tmp")

	_, err = resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": "/tmp"}))
	requireTmpError(t, err, "TEST_TMP_ROOT", "/tmp")
}

func TestResolveTmpRootRejectsMissingUnsafeRootUnderTmp(t *testing.T) {
	base := tmpBase(t)
	fi, err := os.Stat("/tmp")
	if err != nil {
		t.Skipf("stat /tmp: %v", err)
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm()&0o022 == 0 {
		t.Skipf("/tmp is not a shared sticky directory (mode %v)", fi.Mode())
	}

	unique := filepath.Join("/tmp", fmt.Sprintf("voicego-tmp-unsafe-%d", os.Getpid()))
	if _, err := os.Lstat(unique); err == nil {
		t.Skipf("unsafe test path %s already exists", unique)
	}
	_, err = resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": unique}))
	requireTmpError(t, err, "TEST_TMP_ROOT", unique)
	if _, statErr := os.Lstat(unique); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unsafe missing root %s was created or stat failed: %v", unique, statErr)
	}

	const literalUnsafe = "/tmp/unsafe"
	if _, err := os.Lstat(literalUnsafe); errors.Is(err, os.ErrNotExist) {
		_, err = resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": literalUnsafe}))
		requireTmpError(t, err, "TEST_TMP_ROOT", literalUnsafe)
		if _, statErr := os.Lstat(literalUnsafe); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s was created or stat failed: %v", literalUnsafe, statErr)
		}
	}
}

func TestResolveTmpRootRejectsUnsafeExistingDir(t *testing.T) {
	base := tmpBase(t)
	bad := filepath.Join(base, "bad")
	tmpDir(t, bad, 0o777)

	_, err := resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": bad}))
	requireTmpError(t, err, bad, "writable")
}

func TestResolveTmpRootRejectsSharedAncestor(t *testing.T) {
	base := tmpBase(t)
	anc := filepath.Join(base, "anc")
	child := filepath.Join(anc, "child")
	tmpDir(t, anc, 0o770)
	tmpDir(t, child, 0o700)

	_, err := resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": child}))
	requireTmpError(t, err, anc, "writable")
}

func TestResolveTmpRootRejectsReadOnlyParent(t *testing.T) {
	base := tmpBase(t)
	ro := filepath.Join(base, "ro")
	tmpDir(t, ro, 0o500)
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })

	_, err := resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": filepath.Join(ro, "new")}))
	requireTmpError(t, err, ro, "writable")

	_, err = resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": ro}))
	requireTmpError(t, err, ro, "writable")
}

func TestResolveTmpRootRejectsNonDirectory(t *testing.T) {
	base := tmpBase(t)
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}

	_, err := resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": file}))
	requireTmpError(t, err, file, "not a directory")
}

func TestResolveTmpRootResolvesSafeSymlinkAndRejectsDangling(t *testing.T) {
	base := tmpBase(t)
	target := filepath.Join(base, "target")
	tmpDir(t, target, 0o700)
	link := filepath.Join(base, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	got, err := resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": link}))
	if err != nil {
		t.Fatalf("resolveTmpRoot(symlink): %v", err)
	}
	if want := tmpCanon(t, target); got != want {
		t.Fatalf("root = %q, want symlink target %q", got, want)
	}

	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "missing-target"), dangling); err != nil {
		t.Fatalf("symlink dangling: %v", err)
	}
	_, err = resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": dangling}))
	requireTmpError(t, err, dangling, "symlink")
}

func TestResolveTmpRootRejectsFilesystemRoot(t *testing.T) {
	base := tmpBase(t)
	_, err := resolveTmpRoot(base, tmpEnv(map[string]string{"TEST_TMP_ROOT": "/"}))
	requireTmpError(t, err, "refusing filesystem root")
}
