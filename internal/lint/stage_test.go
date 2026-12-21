package lint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigStaging_ModeCleanupAndSanitize(t *testing.T) {
	base := filepath.Join(t.TempDir(), "runtime")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}

	st, err := NewConfigStaging(base)
	if err != nil {
		t.Fatalf("NewConfigStaging: %v", err)
	}
	dir := st.Dir()
	if dir == "" {
		t.Fatal("empty staging dir")
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("staging dir mode = %04o, want 0700", fi.Mode().Perm())
	}
	if !strings.HasPrefix(filepath.Dir(dir), base) {
		t.Fatalf("staging dir %s not under %s", dir, base)
	}

	p1, err := st.StageEngineConfig("../evil name", []byte("a = 1\n"))
	if err != nil {
		t.Fatalf("StageEngineConfig: %v", err)
	}
	fi, err = os.Lstat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("staged file mode = %04o, want 0600", fi.Mode().Perm())
	}
	if filepath.Dir(p1) != dir {
		t.Fatalf("staged file %s outside staging dir %s", p1, dir)
	}
	if strings.ContainsAny(filepath.Base(p1), `/\`) || filepath.Base(p1) == "." || filepath.Base(p1) == ".." {
		t.Fatalf("unsanitized staged basename %q", filepath.Base(p1))
	}
	got, err := os.ReadFile(p1)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "a = 1\n" {
		t.Fatalf("staged contents = %q", got)
	}
	p2, err := st.StageFile("other", ".toml", []byte("b = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p2 == p1 {
		t.Fatal("second staged file reused first path")
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("staging dir still present after Close: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := st.StageFile("x", ".toml", []byte("x")); err == nil {
		t.Fatal("StageFile after Close should fail")
	}
}

func TestConfigStaging_RejectsUnsafeWorkDir(t *testing.T) {
	base := filepath.Join(t.TempDir(), "insecure")
	if err := os.MkdirAll(base, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := NewConfigStaging(base); err == nil {
		t.Fatal("NewConfigStaging accepted group-writable work dir")
	}

	if _, err := NewConfigStaging("relative/path"); err == nil {
		t.Fatal("NewConfigStaging accepted relative work dir")
	}
}

func TestStageEngineConfig_OneShot(t *testing.T) {
	base := filepath.Join(t.TempDir(), "rt")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	path, cleanup, err := StageEngineConfig(base, "eng", []byte("voice = \"x\"\n"))
	if err != nil {
		t.Fatalf("StageEngineConfig: %v", err)
	}
	if cleanup == nil {
		t.Fatal("nil cleanup")
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %04o, want 0600", fi.Mode().Perm())
	}
	dir := filepath.Dir(path)
	cleanup()
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("staging dir remains after cleanup: %v", err)
	}
}
