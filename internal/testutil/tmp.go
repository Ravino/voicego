package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// TmpRoot returns the active project scratch root for test helpers:
// a per-run TMPDIR supplied by scripts/with_test_tmp.sh (when it lives under
// the configured test root), an explicit TEST_TMP_ROOT /
// VOICEGO_TEST_TMP_ROOT override, an explicit caller TMPDIR, or
// <module root>/tmp. It never silently falls back to root /tmp.
func TmpRoot(tb testing.TB) string {
	tb.Helper()
	explicit := os.Getenv("TEST_TMP_ROOT")
	if explicit == "" {
		explicit = os.Getenv("VOICEGO_TEST_TMP_ROOT")
	}
	tmpdir := os.Getenv("TMPDIR")
	if tmpdir != "" && explicit != "" && pathWithin(tmpdir, explicit) {
		return tmpdir
	}
	if explicit != "" {
		return explicit
	}
	if tmpdir != "" {
		return tmpdir
	}
	root := filepath.Join(ModuleRoot(tb), "tmp")
	if err := os.MkdirAll(root, 0o700); err != nil {
		tb.Fatalf("create project tmp root %s: %v", root, err)
	}
	return root
}
