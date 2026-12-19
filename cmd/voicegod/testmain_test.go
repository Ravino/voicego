package main

import (
	"os"
	"sync"
	"testing"
)

// Build-once test helper binaries live in temp dirs created with
// os.MkdirTemp (short names keep AF_UNIX paths safe, and they survive
// across tests in one package run). They are removed in TestMain after the
// package's tests finish so a direct `go test ./cmd/voicegod` leaves no
// ~200 MB of stub binaries behind in TMPDIR; Makefile test/race runs also
// wrap TMPDIR in scripts/with_test_tmp.sh as a second safety net.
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
