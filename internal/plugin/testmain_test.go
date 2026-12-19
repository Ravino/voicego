package enginehost

import (
	"os"
	"sync"
	"testing"
)

// Build-once plugin test binaries are created in temp dirs with a short
// prefix (os.MkdirTemp) so tests that embed TMPDIR in paths stay short and the
// cached binary is shared across the package's tests. TestMain removes them
// after the package run so a direct `go test ./internal/plugin` does not leak
// stub binaries in TMPDIR; `make test`/`make race` also use
// scripts/with_test_tmp.sh, which removes its per-run TMPDIR on exit.
var (
	testBuildDirsMu sync.Mutex
	testBuildDirs   []string
)

func newTestBuildDir(prefix string) (string, error) {
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", err
	}
	testBuildDirsMu.Lock()
	testBuildDirs = append(testBuildDirs, dir)
	testBuildDirsMu.Unlock()
	return dir, nil
}

func cleanupTestBuildDirs() {
	testBuildDirsMu.Lock()
	dirs := testBuildDirs
	testBuildDirs = nil
	testBuildDirsMu.Unlock()
	for _, dir := range dirs {
		_ = os.RemoveAll(dir)
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	cleanupTestBuildDirs()
	os.Exit(code)
}
